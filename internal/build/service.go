package build

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"deepapps/internal/config"
	"deepapps/internal/docker"
	"deepapps/internal/event"
	"deepapps/internal/model"

	"gorm.io/gorm"
)

// Job 是一个待执行的构建任务。
// 它只携带 worker 需要的字段，不携带 *App 指针，避免 builder 反查业务表。
type Job struct {
	AppID    string // 应用 ID
	Owner    uint64 // 属主用户 ID（并发限制与事件都按它分组）
	Revision uint32 // 版本号
	BuildID  string // 构建 ID
	Kind     string // 应用形态，决定 Dockerfile 模板
	Port     int    // 容器内监听端口
}

// OnBuilt 是构建成功后的回调。
//
// 接口定义在消费方（build），实现方是 internal/app：
// 构建只负责「造镜像」，起容器/健康检查/裁剪属于应用业务。
// 这样 build 不需要 import app，两个包不会成环。
type OnBuilt interface {
	// DeployBuilt 用刚构建好的镜像部署应用；返回错误表示部署失败。
	DeployBuilt(ctx context.Context, job Job) error
	// BuildFailed 在镜像构建阶段失败时回调，用于把应用状态从 building 收敛为 failed。
	// 没有这个回调，应用会永远停在 building——既不能反代，也不能 start。
	BuildFailed(ctx context.Context, job Job, reason string)
}

// Service 管理 revision 状态与构建队列。
type Service struct {
	db     *gorm.DB
	cfg    *config.Config
	engine docker.API
	events *event.Service
	logger *slog.Logger

	// mu 保护下面的队列与计数。
	mu          sync.Mutex
	pending     []Job          // 等待中（可能因单用户并发限制而排队）
	active      int            // 正在执行的构建数
	ownerActive map[uint64]int // 各 owner 正在执行的构建数
	wake        chan struct{}  // 唤醒调度循环
	// inflight 记录「已入队或正在构建」的任务，键是 appID:revision。
	// 用于 POST /build 的幂等：同一版本重复触发时返回同一个 build_id，不重复入队。
	inflight map[string]string

	onBuilt OnBuilt // 构建成功回调，bootstrap 注入
}

// NewService 创建构建服务。
func NewService(db *gorm.DB, cfg *config.Config, engine docker.API, events *event.Service, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		db:          db,
		cfg:         cfg,
		engine:      engine,
		events:      events,
		logger:      logger,
		ownerActive: map[uint64]int{},
		wake:        make(chan struct{}, 1),
		inflight:    map[string]string{},
	}
}

// SetOnBuilt 注入部署回调。必须在 Run 之前调用。
func (s *Service) SetOnBuilt(h OnBuilt) { s.mu.Lock(); s.onBuilt = h; s.mu.Unlock() }

// AllocateRevision 为一个新上传的源码分配版本号并插入记录（状态 submitted）。
//
// 版本号在事务里 MAX+1 求得，并发上传时靠 UNIQUE(app_id, revision) 兜底重试。
// 这里也决定了「一个 revision = 一份源码 = 一个镜像」的对齐关系。
func (s *Service) AllocateRevision(ctx context.Context, appID string, sourceBytes int64) (*Build, error) {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		b := &Build{
			ID:          model.NewBuildID(),
			AppID:       appID,
			Status:      RevisionSubmitted,
			SourceBytes: sourceBytes,
			CreatedAt:   model.Now(),
			UpdatedAt:   model.Now(),
		}

		tx := s.db.WithContext(ctx).Begin()
		if tx.Error != nil {
			return nil, tx.Error
		}
		rev, err := dalNextRevision(ctx, tx, appID)
		if err != nil {
			tx.Rollback()
			return nil, fmt.Errorf("分配版本号: %w", err)
		}
		b.Revision = rev
		if err := tx.Create(b).Error; err != nil {
			tx.Rollback()
			lastErr = err
			if isUnique(err) {
				continue
			}
			return nil, err
		}
		if err := tx.Commit().Error; err != nil {
			lastErr = err
			continue
		}
		return b, nil
	}
	return nil, fmt.Errorf("分配版本号失败: %w", lastErr)
}

// Get 按 app + build id 查询。
func (s *Service) Get(ctx context.Context, appID, buildID string) (*Build, error) {
	return dalGetBuild(ctx, s.db, appID, buildID)
}

// ByRevision 按 app + revision 查询。
func (s *Service) ByRevision(ctx context.Context, appID string, revision uint32) (*Build, error) {
	return dalGetByRevision(ctx, s.db, appID, revision)
}

// ListByApp 列出某 app 的全部版本（最新在前）。
func (s *Service) ListByApp(ctx context.Context, appID string) ([]Build, error) {
	return dalListBuilds(ctx, s.db, appID)
}

// PickPending 选出要构建的版本。
//
// revision > 0：构建指定版本（用于失败重试）；
// revision == 0：取最新的 submitted/failed 版本。
// 已经 built/running/superseded 的版本不能重复构建——镜像已存在，
// 要么 restart，要么 rollback，要么重新上传源码产生新版本。
func (s *Service) PickPending(ctx context.Context, appID string, revision uint32) (*Build, error) {
	if revision > 0 {
		b, err := dalGetByRevision(ctx, s.db, appID, revision)
		if err != nil {
			return nil, err
		}
		if b.Status != RevisionSubmitted && b.Status != RevisionFailed {
			return nil, fmt.Errorf("%w: 版本 r%d 当前状态为 %s，不能重复构建", ErrNoPending, revision, b.Status)
		}
		return b, nil
	}
	b, err := dalLatestPending(ctx, s.db, appID)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, fmt.Errorf("%w: 没有待构建的源码，请先上传源码", ErrNoPending)
	}
	return b, nil
}

// Enqueue 把任务放进队列。队列满返回 ErrQueueFull（映射为 quota_exceeded）。
func (s *Service) Enqueue(job Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending)+s.active >= s.cfg.Build.QueueSize {
		return ErrQueueFull
	}
	s.pending = append(s.pending, job)
	s.inflight[inflightKey(job.AppID, job.Revision)] = job.BuildID
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}

// Run 启动调度循环：按「全局 2 / 单用户 1」把待办任务派成 goroutine。
//
// 不用固定 worker + channel 的原因：channel 会带来队头阻塞——
// 同一用户的第二个任务占住 worker 等待用户并发配额，会挡住别的用户。
// 这里用「调度器挑选」：只挑当前满足并发条件的任务，挑不到就等下一轮。
func (s *Service) Run(ctx context.Context) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	var wg sync.WaitGroup
	dispatch := func() {
		jobs := s.takeDispatchable()
		for _, job := range jobs {
			job := job
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.process(ctx, job)
			}()
		}
	}

	for {
		dispatch()
		select {
		case <-ctx.Done():
			// 等正在跑的构建收尾：ctx 取消会让 ImageBuild 的连接断开。
			done := make(chan struct{})
			go func() { wg.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				s.logger.Warn("构建收尾超时，强制退出")
			}
			return nil
		case <-s.wake:
		case <-ticker.C:
		}
	}
}

// takeDispatchable 从待办里挑出可以立刻执行的任务，并更新计数。
func (s *Service) takeDispatchable() []Job {
	s.mu.Lock()
	defer s.mu.Unlock()

	limit := s.cfg.Build.GlobalConcurrency
	picked := make([]Job, 0, limit)
	remain := make([]Job, 0, len(s.pending))

	for _, job := range s.pending {
		if len(picked)+s.active >= limit {
			remain = append(remain, job)
			continue
		}
		if s.ownerActive[job.Owner] >= s.cfg.Build.PerOwnerConcurrency {
			remain = append(remain, job)
			continue
		}
		s.ownerActive[job.Owner]++
		picked = append(picked, job)
	}
	s.pending = remain
	s.active += len(picked)
	return picked
}

// finishJob 回收并发配额。
func (s *Service) finishJob(job Job) {
	s.mu.Lock()
	s.active--
	if n := s.ownerActive[job.Owner] - 1; n > 0 {
		s.ownerActive[job.Owner] = n
	} else {
		delete(s.ownerActive, job.Owner)
	}
	delete(s.inflight, inflightKey(job.AppID, job.Revision))
	s.mu.Unlock()
	// 唤醒调度：可能还有别的任务在等配额。
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// InFlight 返回某版本正在排队或构建中的 build_id。
// 用于 POST /build 的幂等语义：重复触发不会产生第二个构建任务。
func (s *Service) InFlight(appID string, revision uint32) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.inflight[inflightKey(appID, revision)]
	return id, ok
}

// inflightKey 拼在途任务的键。
func inflightKey(appID string, revision uint32) string {
	return appID + ":" + strconv.FormatUint(uint64(revision), 10)
}

// PendingCount 返回排队中 + 执行中的任务数（健康检查用）。
func (s *Service) PendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending) + s.active
}

// MarkRunning 把某版本设为运行中（旧版本 → superseded）。
func (s *Service) MarkRunning(ctx context.Context, appID string, revision uint32) error {
	return dalMarkRunning(ctx, s.db, appID, revision)
}

// MarkStopped 把某版本从 running 改回 built（停止但镜像保留）。
func (s *Service) MarkStopped(ctx context.Context, appID string, revision uint32) error {
	return dalMarkStatus(ctx, s.db, appID, revision, RevisionBuilt, "")
}

// MarkDeployFailed 部署阶段失败时把该版本标为 failed。
// 构建成功但容器起不来/健康检查不过，最终是「这个版本没跑起来」，所以状态要一致。
func (s *Service) MarkDeployFailed(ctx context.Context, appID string, revision uint32, reason string) error {
	return dalMarkStatus(ctx, s.db, appID, revision, RevisionFailed, reason)
}

// MarkBuilt 把版本标回 built（回滚目标恢复成「可运行」语义）。
func (s *Service) MarkBuilt(ctx context.Context, appID string, revision uint32) error {
	return dalMarkStatus(ctx, s.db, appID, revision, RevisionBuilt, "")
}

// InterruptBuilding 把重启前遗留的 building 收敛为 failed。
func (s *Service) InterruptBuilding(ctx context.Context, reason string) (int64, error) {
	return dalInterruptBuilding(ctx, s.db, reason)
}

// isUnique 判断唯一索引冲突（避免 import 具体驱动包）。
func isUnique(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return errors.Is(err, gorm.ErrDuplicatedKey) ||
		contains(msg, "UNIQUE constraint failed") ||
		contains(msg, "unique constraint")
}

// contains 是大小写不敏感的子串判断（只用于错误文本）。
func contains(s, sub string) bool {
	if len(sub) > len(s) {
		return false
	}
	for i := 0; i+len(sub) <= len(s); i++ {
		if equalFold(s[i:i+len(sub)], sub) {
			return true
		}
	}
	return false
}

// equalFold 是 ASCII 大小写不敏感比较。
func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 32
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 32
		}
		if ca != cb {
			return false
		}
	}
	return true
}
