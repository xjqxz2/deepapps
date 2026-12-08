package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"deepapps/internal/build"
	"deepapps/internal/config"
	"deepapps/internal/docker"
	"deepapps/internal/event"
	"deepapps/internal/model"

	"gorm.io/gorm"
)

// CreateRequest 是创建应用的入参（控制器只做 JSON 绑定）。
type CreateRequest struct {
	Name       string  `json:"name"`        // 展示名，1–48 字符
	Slug       string  `json:"slug"`        // URL 片段，可选；缺省从 name 派生
	Kind       string  `json:"kind"`        // static / node / python / go
	BaseImage  string  `json:"base_image"`  // 可选，白名单校验
	Port       int     `json:"port"`        // 容器内端口，默认 8080
	MemoryMB   int64   `json:"memory_mb"`   // 内存上限（MB）
	CPU        float64 `json:"cpu"`         // CPU 上限（核）
	TTLSeconds int     `json:"ttl_seconds"` // TTL 秒数；-1 表示永不过期
}

// Item 是列表项：库记录 + 容器实况（容器不存在时 Container 为 nil）。
type Item struct {
	App       *App                  // 库记录
	Container *docker.ContainerView // 容器实况，可能为 nil
}

// RevisionView 是详情里的版本项。
type RevisionView struct {
	Build        build.Build // 版本记录
	ImagePresent bool        // 镜像是否还在（false 表示已被裁剪，不可回滚）
}

// Detail 是应用详情。
type Detail struct {
	App       *App                  // 库记录
	Container *docker.ContainerView // 容器实况，可能为 nil
	Stats     *docker.Stats         // 资源采样，容器未运行时为 nil
	Revisions []RevisionView        // 版本历史（最新在前）
}

// LifecycleResult 是启停/重启/回滚的结果。
type LifecycleResult struct {
	App         *App                  // 操作后的库记录
	Container   *docker.ContainerView // 容器实况
	StartupMS   int64                 // 启动耗时（毫秒）
	Restart     bool                  // 是否来自 restart
	Rollback    bool                  // 是否来自 rollback
	PreviousRev uint32                // 回滚前的版本号
}

// Service 是应用业务的核心。
//
// 它对外只暴露「业务语义」的方法，不泄漏 Docker 细节；对 Docker 的依赖是
// docker.API 接口，测试时换成 docker.Fake 就能在没有 daemon 的机器上跑完整生命周期。
type Service struct {
	db     *gorm.DB
	cfg    *config.Config
	engine docker.API
	builds *build.Service
	events *event.Service
	logger *slog.Logger

	// locks 保证同一 app 的操作串行：并发 start/delete 会把容器删一半。
	// 注意它只解决「单进程内」的并发，跨进程正确性仍以 DB 条件更新 + label 为准。
	locks sync.Map // map[string]*sync.Mutex

	// probe 是健康探测函数。默认走真实 HTTP；单测里替换成恒真实现，
	// 否则假引擎分配的 172.28.x 地址根本连不上，每个用例都要等 60s 超时。
	probe func(ctx context.Context, ip string, port int, path string) bool
}

// NewService 创建应用服务。
func NewService(db *gorm.DB, cfg *config.Config, engine docker.API,
	builds *build.Service, events *event.Service, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		db: db, cfg: cfg, engine: engine, builds: builds, events: events, logger: logger,
		probe: probeHTTP,
	}
}

// SetProbe 替换健康探测实现，仅用于测试。
func (s *Service) SetProbe(fn func(ctx context.Context, ip string, port int, path string) bool) {
	if fn != nil {
		s.probe = fn
	}
}

// lock 锁定某个 app，返回解锁函数。
func (s *Service) lock(id string) func() {
	v, _ := s.locks.LoadOrStore(id, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// ---------- 创建 / 查询 ----------

// Create 创建一个应用记录。只写库，不触碰 Docker。
func (s *Service) Create(ctx context.Context, owner uint64, in CreateRequest) (*App, error) {
	if err := ValidateCreate(s.cfg, &in); err != nil {
		return nil, err
	}

	// 配额：先查再插。并发下可能略超（软限制），与 deeptalk 的额度口径一致。
	n, err := dalCountByOwner(ctx, s.db, owner)
	if err != nil {
		return nil, err
	}
	if int(n) >= s.cfg.Quota.AppsPerOwner {
		return nil, fmt.Errorf("%w: 应用数已达上限 %d", ErrQuotaExceeded, s.cfg.Quota.AppsPerOwner)
	}
	total, err := dalCountAll(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if int(total) >= s.cfg.Quota.TotalApps {
		return nil, fmt.Errorf("%w: 全站应用数已达上限 %d", ErrQuotaExceeded, s.cfg.Quota.TotalApps)
	}

	// 同 owner 下不允许重名，否则列表里分不清。
	if _, err := dalFindByName(ctx, s.db, owner, in.Name); err == nil {
		return nil, fmt.Errorf("%w: 已存在同名应用 %q", ErrConflict, in.Name)
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	slug, err := s.pickSlug(ctx, in.Slug, in.Name)
	if err != nil {
		return nil, err
	}

	now := model.Now()
	app := &App{
		ID:         model.NewAppID(),
		Owner:      owner,
		Name:       in.Name,
		Slug:       slug,
		Kind:       in.Kind,
		Status:     StatusStopped,
		Revision:   0,
		Port:       in.Port,
		MemoryMB:   in.MemoryMB,
		CPU:        in.CPU,
		TTLSeconds: in.TTLSeconds,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	// 容器名在创建时固定下来：它进 label、进事件、进反向代理配置，
	// 之后再变会让 deeptalk 侧的映射失效。
	app.ContainerName = ContainerName(app.ID)

	if err := dalCreate(ctx, s.db, app); err != nil {
		if isUnique(err) {
			return nil, fmt.Errorf("%w: slug 或名称已被占用", ErrConflict)
		}
		return nil, err
	}
	return app, nil
}

// pickSlug 决定最终的 slug：显式指定要保证唯一；缺省则从 name 派生并在冲突时加随机后缀。
func (s *Service) pickSlug(ctx context.Context, requested, name string) (string, error) {
	if requested != "" {
		if _, err := dalFindBySlug(ctx, s.db, requested); err == nil {
			return "", fmt.Errorf("%w: slug %q 已被占用", ErrConflict, requested)
		} else if !errors.Is(err, ErrNotFound) {
			return "", err
		}
		return requested, nil
	}

	base := NormalizeSlug(name)
	if base == "" {
		// 中文名或纯符号名的兜底：app-<6 位随机>。
		base = "app-" + randomSuffix(6)
	}
	candidate := base
	for i := 0; i < 5; i++ {
		if _, err := dalFindBySlug(ctx, s.db, candidate); errors.Is(err, ErrNotFound) {
			return candidate, nil
		} else if err != nil {
			return "", err
		}
		candidate = trimSlug(base, 26) + "-" + randomSuffix(4)
	}
	return "", fmt.Errorf("%w: 无法生成唯一 slug", ErrConflict)
}

// trimSlug 截断 slug 到指定长度（保留合法形态）。
func trimSlug(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return strings.TrimRight(s[:max], "-")
}

// randomSuffix 生成 n 位十六进制随机串（用于 slug 冲突兜底）。
func randomSuffix(n int) string {
	buf := make([]byte, (n+1)/2)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand 失败极罕见；退化成时间戳后缀，保证函数不返回空。
		return fmt.Sprintf("%x", time.Now().UnixNano())[:n]
	}
	return hex.EncodeToString(buf)[:n]
}

// List 列出某 owner 的应用，并批量补齐容器实况。
//
// 容器信息用受限并发拉取（8 路、每路 3s）：一个卡死的容器 inspect
// 不应该让整个列表接口超时——拿不到就标记 unknown。
func (s *Service) List(ctx context.Context, owner uint64, statuses []string, limit, offset int) ([]Item, int64, error) {
	apps, total, err := dalList(ctx, s.db, owner, statuses, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	items := make([]Item, len(apps))
	for i := range apps {
		items[i].App = &apps[i]
	}

	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i := range items {
		items[i].Container = nil // 默认未知
		name := items[i].App.ContainerName
		if name == "" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, name, network string) {
			defer wg.Done()
			defer func() { <-sem }()
			view, err := s.inspectWithTimeout(ctx, name, network, 3*time.Second)
			if err != nil {
				return
			}
			items[idx].Container = view
		}(i, name, NetworkName(items[i].App.Owner))
	}
	wg.Wait()
	return items, total, nil
}

// Detail 返回单个应用的完整状态。
func (s *Service) Detail(ctx context.Context, owner uint64, id string) (*Detail, error) {
	a, err := dalGetForOwner(ctx, s.db, id, owner)
	if err != nil {
		return nil, err
	}

	d := &Detail{App: a}
	// 容器实况：拿不到不等于报错，详情接口要能回答「应用存在但容器没了」。
	if a.ContainerName != "" {
		if view, err := s.inspectWithTimeout(ctx, a.ContainerName, NetworkName(a.Owner), 3*time.Second); err == nil {
			d.Container = view
		}
	}
	// 资源采样：只在运行时做，失败不影响详情。
	if d.Container != nil && d.Container.Running() {
		statsCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if stats, err := s.engine.ContainerStats(statsCtx, a.ContainerName); err == nil {
			d.Stats = stats
		}
		cancel()
	}

	revs, err := s.builds.ListByApp(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	d.Revisions = make([]RevisionView, 0, len(revs))
	for _, b := range revs {
		present, _ := s.engine.ImageExists(ctx, b.Image)
		d.Revisions = append(d.Revisions, RevisionView{Build: b, ImagePresent: present && b.Image != ""})
	}
	return d, nil
}

// Logs 读取容器日志尾部。
func (s *Service) Logs(ctx context.Context, owner uint64, id string, tail int) (*docker.LogResult, string, error) {
	a, err := dalGetForOwner(ctx, s.db, id, owner)
	if err != nil {
		return nil, "", err
	}
	if a.ContainerName == "" {
		return nil, "", ErrContainerGone
	}
	res, err := s.engine.ContainerLogs(ctx, a.ContainerName, tail)
	if err != nil {
		if docker.IsNotFound(err) {
			return nil, a.ContainerName, ErrContainerGone
		}
		return nil, a.ContainerName, err
	}
	return res, a.ContainerName, nil
}

// ---------- 生命周期 ----------

// Start 启动应用：容器在且镜像一致就 docker start，否则按当前镜像重建。
func (s *Service) Start(ctx context.Context, owner uint64, id string) (*LifecycleResult, error) {
	unlock := s.lock(id)
	defer unlock()

	a, err := dalGetForOwner(ctx, s.db, id, owner)
	if err != nil {
		return nil, err
	}
	if a.Status == StatusBuilding {
		return nil, fmt.Errorf("%w: 构建中，暂不能启动", ErrInvalidState)
	}
	if a.Status == StatusRunning {
		// 幂等：已经跑着就直接返回现状，不重启。
		return s.currentResult(ctx, a)
	}
	if a.Revision == 0 {
		return nil, fmt.Errorf("%w: 尚未构建任何版本", ErrImageGone)
	}

	image := build.ImageTag(a.ID, a.Revision)
	if ok, _ := s.engine.ImageExists(ctx, image); !ok {
		return nil, fmt.Errorf("%w: 镜像 %s 已被裁剪，请重新构建", ErrImageGone, image)
	}

	startupMS, view, err := s.bringUp(ctx, a, image, a.Revision)
	if err != nil {
		s.markStartFailed(ctx, a, a.Revision, err)
		return nil, err
	}

	if err := s.markRunning(ctx, a, a.Revision, image); err != nil {
		return nil, err
	}
	s.publish(ctx, a, a.Revision, event.TypeAppStarted, view, event.AppStartedDetail{
		Revision:  a.Revision,
		Health:    "ok",
		StartupMS: startupMS,
	})
	s.prune(ctx, a)

	return &LifecycleResult{App: a, Container: view, StartupMS: startupMS}, nil
}

// Stop 停止应用：只 docker stop，保留容器（日志可查、下次 start 秒级）。
func (s *Service) Stop(ctx context.Context, owner uint64, id string) (*LifecycleResult, error) {
	unlock := s.lock(id)
	defer unlock()

	a, err := dalGetForOwner(ctx, s.db, id, owner)
	if err != nil {
		return nil, err
	}
	if a.Status == StatusBuilding {
		return nil, fmt.Errorf("%w: 构建中，暂不能停止", ErrInvalidState)
	}

	// 幂等：容器可能已经不存在（被外部删了），此时直接对齐 DB 即可。
	if a.ContainerName != "" {
		if err := s.engine.StopContainer(ctx, a.ContainerName, s.cfg.Runtime.StopTimeout); err != nil {
			return nil, err
		}
	}

	now := model.Now()
	if err := dalUpdate(ctx, s.db, a.ID, map[string]any{
		"status":     StatusStopped,
		"expires_at": nil,
		"last_error": "",
		"updated_at": now,
	}); err != nil {
		return nil, err
	}
	if err := s.builds.MarkStopped(ctx, a.ID, a.Revision); err != nil {
		s.logger.Warn("更新版本状态失败", "app_id", a.ID, "err", err)
	}
	a.Status = StatusStopped
	a.ExpiresAt = nil

	// 停下之后容器还在（我们只 stop 不 remove），拿一次快照放进事件里，
	// deeptalk 侧能顺便刷新容器状态。
	view, _ := s.inspectWithTimeout(ctx, a.ContainerName, NetworkName(a.Owner), 3*time.Second)
	s.publish(ctx, a, a.Revision, event.TypeAppStopped, view, event.AppStoppedDetail{
		Revision: a.Revision,
		Reason:   event.ReasonRequested,
	})
	return &LifecycleResult{App: a, Container: view}, nil
}

// Restart 重启应用：不重新构建，容器在就 restart，不在就按镜像重建。
func (s *Service) Restart(ctx context.Context, owner uint64, id string) (*LifecycleResult, error) {
	unlock := s.lock(id)
	defer unlock()

	a, err := dalGetForOwner(ctx, s.db, id, owner)
	if err != nil {
		return nil, err
	}
	if a.Status == StatusBuilding {
		return nil, fmt.Errorf("%w: 构建中，暂不能重启", ErrInvalidState)
	}
	if a.Revision == 0 {
		return nil, fmt.Errorf("%w: 尚未构建任何版本", ErrImageGone)
	}

	startupMS, view, err := s.bringUp(ctx, a, build.ImageTag(a.ID, a.Revision), a.Revision)
	if err != nil {
		s.markStartFailed(ctx, a, a.Revision, err)
		return nil, err
	}
	if err := s.markRunning(ctx, a, a.Revision, build.ImageTag(a.ID, a.Revision)); err != nil {
		return nil, err
	}
	s.publish(ctx, a, a.Revision, event.TypeAppStarted, view, event.AppStartedDetail{
		Revision:  a.Revision,
		Health:    "ok",
		StartupMS: startupMS,
		Restart:   true,
	})
	return &LifecycleResult{App: a, Container: view, StartupMS: startupMS, Restart: true}, nil
}

// Rollback 用历史镜像秒级切回旧版本：不重新构建、不动源码。
func (s *Service) Rollback(ctx context.Context, owner uint64, id string, revision uint32) (*LifecycleResult, error) {
	unlock := s.lock(id)
	defer unlock()

	if revision == 0 {
		return nil, fmt.Errorf("%w: revision 必须为正数", ErrInvalidArgument)
	}
	a, err := dalGetForOwner(ctx, s.db, id, owner)
	if err != nil {
		return nil, err
	}
	if a.Status == StatusBuilding {
		return nil, fmt.Errorf("%w: 构建中，暂不能回滚", ErrInvalidState)
	}

	target, err := s.builds.ByRevision(ctx, a.ID, revision)
	if err != nil {
		if errors.Is(err, build.ErrNotFound) {
			return nil, fmt.Errorf("%w: 版本 r%d 不存在", ErrInvalidArgument, revision)
		}
		return nil, err
	}
	switch target.Status {
	case build.RevisionBuilt, build.RevisionRunning, build.RevisionSuperseded:
		// 可回滚
	default:
		return nil, fmt.Errorf("%w: 版本 r%d 状态为 %s，从未构建成功", ErrInvalidState, revision, target.Status)
	}

	image := build.ImageTag(a.ID, revision)
	if ok, _ := s.engine.ImageExists(ctx, image); !ok {
		return nil, fmt.Errorf("%w: 镜像 %s 已被裁剪，只能从源码重新构建", ErrImageGone, image)
	}

	previous := a.Revision
	startupMS, view, err := s.bringUp(ctx, a, image, revision)
	if err != nil {
		s.markStartFailed(ctx, a, revision, err)
		return nil, err
	}

	// 先切 app.revision 再标版本状态：markRunning 会把其它 running 版本标 superseded。
	if err := s.markRunning(ctx, a, revision, image); err != nil {
		return nil, err
	}
	s.publish(ctx, a, revision, event.TypeAppStarted, view, event.AppStartedDetail{
		Revision:  revision,
		Health:    "ok",
		StartupMS: startupMS,
		Rollback:  true,
	})
	s.prune(ctx, a)

	return &LifecycleResult{
		App: a, Container: view, StartupMS: startupMS,
		Rollback: true, PreviousRev: previous,
	}, nil
}

// Recycle 回收应用（TTL / 闲置）：停容器 + 删容器，镜像与源码保留。
// 由 recycle 包调用，不对外暴露成 HTTP 接口。
func (s *Service) Recycle(ctx context.Context, a *App, reason string, uptime int64) error {
	unlock := s.lock(a.ID)
	defer unlock()

	if a.ContainerName != "" {
		// 回收是「释放资源」语义，用短 grace。
		if err := s.engine.StopContainer(ctx, a.ContainerName, forceStopGrace); err != nil {
			return err
		}
		if err := s.engine.RemoveContainer(ctx, a.ContainerName); err != nil {
			return err
		}
	}
	if err := dalUpdate(ctx, s.db, a.ID, map[string]any{
		"status":     StatusRecycled,
		"expires_at": nil,
	}); err != nil {
		return err
	}
	if err := s.builds.MarkStopped(ctx, a.ID, a.Revision); err != nil {
		s.logger.Warn("更新版本状态失败", "app_id", a.ID, "err", err)
	}

	a.Status = StatusRecycled
	a.ExpiresAt = nil
	s.publish(ctx, a, a.Revision, event.TypeAppRecycled, nil, event.AppRecycledDetail{
		Revision:      a.Revision,
		Reason:        reason,
		UptimeSeconds: uptime,
	})
	s.logger.Info("应用已回收", "app_id", a.ID, "reason", reason)
	return nil
}

// MarkCrashed 处理崩溃/容器丢失：把状态改成 failed 并发事件。
func (s *Service) MarkCrashed(ctx context.Context, a *App, reason string, exitCode int, logTail string) error {
	unlock := s.lock(a.ID)
	defer unlock()

	if err := dalUpdate(ctx, s.db, a.ID, map[string]any{
		"status":     StatusFailed,
		"last_error": reason,
		"expires_at": nil,
	}); err != nil {
		return err
	}
	if err := s.builds.MarkDeployFailed(ctx, a.ID, a.Revision, reason); err != nil {
		s.logger.Warn("更新版本状态失败", "app_id", a.ID, "err", err)
	}
	a.Status = StatusFailed
	a.LastError = reason

	s.publish(ctx, a, a.Revision, event.TypeAppCrashed, nil, event.AppCrashedDetail{
		Revision: a.Revision,
		Reason:   reason,
		ExitCode: exitCode,
		LogTail:  event.TruncateTail(logTail, s.cfg.Event.LogTailBytes),
	})
	return nil
}

// Delete 彻底删除应用：容器 → 卷 → 镜像 → 源码 → 库记录。
//
// 顺序很重要：先发事件（此时 app 记录还在，owner/revision 都拿得到），
// 再删资源，最后删行。Docker 侧删除失败时保留库记录，让调用方可以重试。
func (s *Service) Delete(ctx context.Context, owner uint64, id string) (map[string]int, error) {
	unlock := s.lock(id)
	defer unlock()

	a, err := dalGetForOwner(ctx, s.db, id, owner)
	if err != nil {
		return nil, err
	}

	// 事件必须在删除前入 outbox。
	s.publish(ctx, a, a.Revision, event.TypeAppDeleted, nil, event.AppDeletedDetail{Revision: a.Revision})
	// 历史事件已经没有接收方意义：标记放弃，只留刚发出的 app.deleted 继续投递。
	if s.events != nil {
		if n, err := s.events.AbandonPendingExceptLast(ctx, a.ID); err != nil {
			s.logger.Warn("放弃历史事件失败", "app_id", a.ID, "err", err)
		} else if n > 0 {
			s.logger.Info("已放弃历史事件", "app_id", a.ID, "count", n)
		}
	}

	removed := map[string]int{"containers": 0, "volumes": 0, "images": 0, "source_dirs": 0}

	if a.ContainerName != "" {
		if err := s.engine.StopContainer(ctx, a.ContainerName, s.cfg.Runtime.StopTimeout); err != nil {
			return nil, fmt.Errorf("停止容器失败: %w", err)
		}
		if err := s.engine.RemoveContainer(ctx, a.ContainerName); err != nil {
			return nil, fmt.Errorf("删除容器失败: %w", err)
		}
		removed["containers"] = 1
	}
	if err := s.engine.RemoveVolume(ctx, VolumeName(a.ID)); err != nil {
		return nil, fmt.Errorf("删除数据卷失败: %w", err)
	}
	removed["volumes"] = 1

	revs, err := s.builds.ListByApp(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	for _, b := range revs {
		tag := imageTagOf(a, b)
		if tag == "" {
			continue
		}
		if err := s.engine.RemoveImage(ctx, tag); err != nil {
			s.logger.Warn("删除镜像失败（继续）", "image", tag, "err", err)
			continue
		}
		removed["images"]++
	}

	// 源码目录删除失败只记日志：它不影响「应用已删除」这个事实。
	if err := os.RemoveAll(s.cfg.SourceRoot(a.ID)); err != nil {
		s.logger.Warn("删除源码目录失败", "app_id", a.ID, "err", err)
	} else {
		removed["source_dirs"] = len(revs)
	}

	if err := s.db.WithContext(ctx).Where("app_id = ?", a.ID).Delete(&build.Build{}).Error; err != nil {
		return nil, err
	}
	if err := dalDelete(ctx, s.db, a.ID); err != nil {
		return nil, err
	}
	return removed, nil
}

// ---------- 内部辅助 ----------

// currentResult 返回「已经是目标状态」时的一致性响应。
func (s *Service) currentResult(ctx context.Context, a *App) (*LifecycleResult, error) {
	var view *docker.ContainerView
	if a.ContainerName != "" {
		view, _ = s.inspectWithTimeout(ctx, a.ContainerName, NetworkName(a.Owner), 3*time.Second)
	}
	return &LifecycleResult{App: a, Container: view}, nil
}

// inspectWithTimeout 带超时的容器查询（列表/详情里用，避免慢容器拖垮整个请求）。
func (s *Service) inspectWithTimeout(ctx context.Context, name, network string, timeout time.Duration) (*docker.ContainerView, error) {
	if name == "" {
		return nil, docker.ErrNotFound
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return s.engine.InspectContainerInNetwork(ctx, name, network)
}

// markRunning 落地「运行中」状态：app 状态、版本状态、TTL 三个字段一起改。
func (s *Service) markRunning(ctx context.Context, a *App, revision uint32, image string) error {
	now := model.Now()
	fields := map[string]any{
		"status":         StatusRunning,
		"revision":       revision,
		"image":          image,
		"last_access_at": now,
		"last_error":     "",
		"expires_at":     nil,
	}
	// ttl_seconds=0 表示永不过期，此时 expires_at 保持 NULL。
	if a.TTLSeconds > 0 {
		expires := now.Add(time.Duration(a.TTLSeconds) * time.Second)
		fields["expires_at"] = expires
		a.ExpiresAt = &expires
	}
	if err := dalUpdate(ctx, s.db, a.ID, fields); err != nil {
		return err
	}
	if err := s.builds.MarkRunning(ctx, a.ID, revision); err != nil {
		return err
	}
	a.Status = StatusRunning
	a.Revision = revision
	a.Image = image
	a.LastError = ""
	return nil
}

// markStartFailed 记录启动失败并清理半成品容器。
func (s *Service) markStartFailed(ctx context.Context, a *App, revision uint32, cause error) {
	if a.ContainerName != "" {
		// 失败清理同样用短 grace：容器已经跑不起来了，没必要再等它优雅退出。
		_ = s.engine.StopContainer(ctx, a.ContainerName, forceStopGrace)
		_ = s.engine.RemoveContainer(ctx, a.ContainerName)
	}
	msg := cause.Error()
	if err := dalUpdate(ctx, s.db, a.ID, map[string]any{
		"status":     StatusFailed,
		"last_error": msg,
		"expires_at": nil,
	}); err != nil {
		s.logger.Error("记录启动失败状态失败", "app_id", a.ID, "err", err)
	}
	if err := s.builds.MarkDeployFailed(ctx, a.ID, revision, msg); err != nil {
		s.logger.Warn("更新版本状态失败", "app_id", a.ID, "err", err)
	}
	a.Status = StatusFailed
	a.LastError = msg

	logTail := ""
	// 启动失败时带一点容器日志尾部，deeptalk 侧不用再点一次日志接口。
	if a.ContainerName != "" {
		if logs, err := s.engine.ContainerLogs(ctx, a.ContainerName, 50); err == nil && logs != nil {
			logTail = logs.Log
		}
	}
	s.publish(ctx, a, revision, event.TypeAppCrashed, nil, event.AppCrashedDetail{
		Revision: revision,
		Reason:   event.ReasonHealthCheckFailed,
		LogTail:  event.TruncateTail(logTail, s.cfg.Event.LogTailBytes),
	})
}

// publish 是事件发布的薄封装：失败只记日志，不影响部署结论。
func (s *Service) publish(ctx context.Context, a *App, revision uint32, typ string, view *docker.ContainerView, detail any) {
	if s.events == nil || a == nil {
		return
	}
	var ref *event.ContainerRef
	if view != nil {
		ref = &event.ContainerRef{Name: view.Name, Port: a.Port}
	} else {
		ref = containerRef(a)
	}
	err := s.events.Publish(ctx, event.PublishRequest{
		AppID:     a.ID,
		Owner:     a.Owner,
		Revision:  revision,
		Type:      typ,
		Container: ref,
		Detail:    detail,
	})
	if err != nil {
		s.logger.Error("事件入库失败，部署继续", "type", typ, "app_id", a.ID, "err", err)
	}
}

// containerRef 在没有容器视图时用库记录拼容器引用。
func containerRef(a *App) *event.ContainerRef {
	if a == nil || a.ContainerName == "" {
		return nil
	}
	return &event.ContainerRef{Name: a.ContainerName, Port: a.Port}
}

// isUnique 判断唯一索引冲突。
func isUnique(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "constraint failed")
}

// ---------- 对账（reconcile）用的内部接口 ----------

// ListRunning 列出运行中的应用（回收与对账用）。
func (s *Service) ListRunning(ctx context.Context) ([]App, error) {
	return dalListRunning(ctx, s.db)
}

// ListAll 列出全部应用（对账用）。
func (s *Service) ListAll(ctx context.Context) ([]App, error) {
	return dalListAll(ctx, s.db)
}

// ConverInterrupted 把进程重启前遗留的中间态收敛为 failed。
//
// 为什么必须收敛：`building` / `starting` 只存在于「有活跃任务」的时候，
// 进程一重启任务就没了，状态会永远卡住——应用既不能被代理，也不能被 start。
// 收敛成 failed 是唯一诚实的表达：这次部署中断了。
func (s *Service) ConverInterrupted(ctx context.Context, reason string) (int64, error) {
	list, err := dalListByStatuses(ctx, s.db, []string{StatusBuilding, StatusStarting})
	if err != nil {
		return 0, err
	}
	var n int64
	for i := range list {
		a := &list[i]
		if err := dalUpdate(ctx, s.db, a.ID, map[string]any{
			"status":     StatusFailed,
			"last_error": reason,
		}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// FixStatus 按容器实况修正库状态（对账用，不发事件避免事件风暴）。
func (s *Service) FixStatus(ctx context.Context, a *App, status string) error {
	if a == nil || a.Status == status {
		return nil
	}
	if err := dalUpdate(ctx, s.db, a.ID, map[string]any{"status": status}); err != nil {
		return err
	}
	a.Status = status
	return nil
}

// Adopt 收养一个「有 label 但库里没有」的容器，把它变成一条应用记录。
//
// M1 的验收就是靠它：手工 docker run 一个带 label 的容器，对账后库里能看到。
// 所有能还原的字段都从 label 取；缺失的用默认值，保证不会因为 label 不全而失败。
func (s *Service) Adopt(ctx context.Context, labels map[string]string) (*App, error) {
	appID := labels[dockerLabelApp]
	if appID == "" {
		return nil, fmt.Errorf("%w: 容器缺少 %s 标签", ErrInvalidArgument, dockerLabelApp)
	}
	if _, err := dalGetByID(ctx, s.db, appID); err == nil {
		return nil, nil // 已存在，不需要收养
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	var owner uint64
	if v := labels[dockerLabelOwner]; v != "" {
		if _, err := fmt.Sscanf(v, "%d", &owner); err != nil {
			return nil, fmt.Errorf("%w: owner 标签非法 %q", ErrInvalidArgument, v)
		}
	}

	kind := labels[dockerLabelKind]
	if !build.ValidKind(kind) {
		kind = build.KindStatic // 标签缺失时按最保守的静态应用处理
	}
	port := s.cfg.Runtime.PortDefault
	if v := labels[dockerLabelPort]; v != "" {
		var p int
		if _, err := fmt.Sscanf(v, "%d", &p); err == nil && p > 0 {
			port = p
		}
	}

	slug := labels[dockerLabelSlug]
	if slug == "" || !ValidSlug(slug) {
		slug = NormalizeSlug(appID)
		if slug == "" {
			slug = "app-" + randomSuffix(6)
		}
	}
	// slug 全局唯一：收养时若已被占用，加随机后缀而不是失败。
	if _, err := dalFindBySlug(ctx, s.db, slug); err == nil {
		slug = trimSlug(slug, 24) + "-" + randomSuffix(4)
	}

	name := labels[dockerLabelName]
	if name == "" {
		name = "adopted-" + model.ULIDSuffix(appID)
	}
	if _, err := dalFindByName(ctx, s.db, owner, name); err == nil {
		name = name + "-" + randomSuffix(4)
	}

	var revision uint32
	if v := labels[dockerLabelRevision]; v != "" {
		var r uint32
		if _, err := fmt.Sscanf(v, "%d", &r); err == nil {
			revision = r
		}
	}

	now := model.Now()
	a := &App{
		ID:            appID,
		Owner:         owner,
		Name:          name,
		Slug:          slug,
		Kind:          kind,
		Status:        StatusStopped,
		Revision:      revision,
		Port:          port,
		MemoryMB:      s.cfg.Runtime.MemoryMBDefault,
		CPU:           s.cfg.Runtime.CPUDefault,
		TTLSeconds:    s.cfg.Runtime.TTLSecondsDefault,
		ContainerName: ContainerName(appID),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if revision > 0 {
		a.Image = build.ImageTag(appID, revision)
	}
	if err := dalCreate(ctx, s.db, a); err != nil {
		return nil, err
	}
	s.logger.Info("已收养容器", "app_id", appID, "owner", owner, "revision", revision)
	return a, nil
}

// MarkExited 处理「应用自己以 0 退出」：状态改为 stopped，并发 app.stopped。
// 与 Recycle 的区别：这是应用主动结束，不是我们回收，语义上要区分开。
func (s *Service) MarkExited(ctx context.Context, a *App, exitCode int) error {
	unlock := s.lock(a.ID)
	defer unlock()

	if err := dalUpdate(ctx, s.db, a.ID, map[string]any{
		"status":     StatusStopped,
		"expires_at": nil,
	}); err != nil {
		return err
	}
	if err := s.builds.MarkStopped(ctx, a.ID, a.Revision); err != nil {
		s.logger.Warn("更新版本状态失败", "app_id", a.ID, "err", err)
	}
	a.Status = StatusStopped
	a.ExpiresAt = nil

	s.publish(ctx, a, a.Revision, event.TypeAppStopped, nil, event.AppStoppedDetail{
		Revision: a.Revision,
		Reason:   event.ReasonExitZero,
		ExitCode: exitCode,
	})
	return nil
}

// BuildFailed 实现 build.OnBuilt：镜像构建失败时把应用状态收敛为 failed。
//
// 为什么必须收敛：TriggerBuild 已经把状态改成 building，如果构建失败没人改回来，
// 应用会永远停在中间态——列表里显示「构建中」，start/stop 都会被状态机拒绝。
func (s *Service) BuildFailed(ctx context.Context, job build.Job, reason string) {
	unlock := s.lock(job.AppID)
	defer unlock()

	a, err := dalGetByID(ctx, s.db, job.AppID)
	if err != nil {
		s.logger.Warn("构建失败回调时读取应用失败", "app_id", job.AppID, "err", err)
		return
	}
	if a.Status != StatusBuilding {
		// 状态已被别的路径改过（例如用户删除了应用），不要覆盖。
		return
	}
	if err := dalUpdate(ctx, s.db, a.ID, map[string]any{
		"status":     StatusFailed,
		"last_error": reason,
	}); err != nil {
		s.logger.Error("收敛构建失败状态失败", "app_id", a.ID, "err", err)
		return
	}
	a.Status = StatusFailed
	a.LastError = reason
	// 失败也要裁剪：旧版本该留的还是只留 3 个，避免失败重试把磁盘撑满。
	s.prune(ctx, a)
}
