package recycle

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"deepapps/internal/app"
	"deepapps/internal/config"
	"deepapps/internal/docker"
	"deepapps/internal/model"
)

// Service 周期扫描运行中的应用，按 TTL / 闲置执行回收。
//
// 闲置信号说明（重要取舍）：deepapps 不在用户请求链路上，看不到 HTTP 访问。
// 唯一无侵入的信号是容器网卡的累计收发字节：两次采样有增长，就说明有人在用。
// 因此运行期**不做周期健康探测**——那会产生我们自己的流量，把闲置判定永远刷新。
type Service struct {
	cfg    *config.Config
	apps   *app.Service
	engine docker.API
	logger *slog.Logger

	// mu 保护 lastNet：记录每个 app 上一次观测到的网卡累计字节。
	mu      sync.Mutex
	lastNet map[string]uint64
	// running 是进程内单飞锁，防止手动扫描与周期扫描并发执行。
	running sync.Mutex
}

// NewService 创建回收服务。
func NewService(cfg *config.Config, apps *app.Service, engine docker.API, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		cfg:     cfg,
		apps:    apps,
		engine:  engine,
		logger:  logger,
		lastNet: map[string]uint64{},
	}
}

// Run 启动周期扫描，ctx 取消后退出。
func (s *Service) Run(ctx context.Context) error {
	if !s.cfg.Recycle.Enabled {
		s.logger.Info("回收已关闭（recycle.enabled=false）")
		<-ctx.Done()
		return nil
	}

	interval := s.cfg.Recycle.ScanInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, err := s.ScanOnce(ctx); err != nil {
				s.logger.Error("回收扫描失败", "err", err)
			}
		}
	}
}

// ScanOnce 执行一轮扫描，返回本轮回收的应用数。
// 导出的原因是手动排障与单测都要能触发一轮，而不必等定时器。
func (s *Service) ScanOnce(ctx context.Context) (int, error) {
	s.running.Lock()
	defer s.running.Unlock()

	list, err := s.apps.ListRunning(ctx)
	if err != nil {
		return 0, err
	}

	now := model.Now()
	recycled := 0

	for i := range list {
		a := &list[i]
		// 先观测活动（可能刷新 last_access_at），再判定是否回收。
		// 顺序不能反：如果先判定，刚被访问过的应用会被误回收。
		if touched := s.observeActivity(ctx, a); touched {
			if err := s.apps.Touch(ctx, a.ID); err != nil {
				s.logger.Warn("更新活动时间失败", "app_id", a.ID, "err", err)
			}
			latest := model.Now()
			a.LastAccessAt = &latest
		}

		decision := Decide(Input{
			Status:       a.Status,
			ExpiresAt:    a.ExpiresAt,
			LastAccessAt: a.LastAccessAt,
		}, now, s.cfg.Recycle.Idle)
		if !decision.Recycle {
			continue
		}

		uptime := s.uptime(ctx, a)
		if err := s.apps.Recycle(ctx, a, decision.Reason, uptime); err != nil {
			s.logger.Error("回收失败", "app_id", a.ID, "reason", decision.Reason, "err", err)
			continue
		}
		s.forgetNet(a.ID)
		recycled++
	}
	return recycled, nil
}

// observeActivity 采样容器网卡流量，判断相对上次是否有增长。
// 没有容器、容器未运行时返回 false（不刷新活动时间，让闲置判定继续推进）。
func (s *Service) observeActivity(ctx context.Context, a *app.App) bool {
	if a.ContainerName == "" {
		return false
	}
	statsCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	stats, err := s.engine.ContainerStats(statsCtx, a.ContainerName)
	if err != nil {
		// 容器未运行是很正常的（刚被停掉/回收），不刷日志噪音。
		return false
	}
	total := stats.NetRxBytes + stats.NetTxBytes

	s.mu.Lock()
	prev, ok := s.lastNet[a.ID]
	s.lastNet[a.ID] = total
	s.mu.Unlock()

	// 第一次采样没有基线，不算活动：否则每个应用刚启动就会被刷一次。
	if !ok {
		return false
	}
	return total > prev
}

// forgetNet 清理采样基线（应用被回收/删除后不再需要）。
func (s *Service) forgetNet(appID string) {
	s.mu.Lock()
	delete(s.lastNet, appID)
	s.mu.Unlock()
}

// uptime 返回容器已运行秒数；拿不到容器时退化为 0。
func (s *Service) uptime(ctx context.Context, a *app.App) int64 {
	if a.ContainerName == "" {
		return 0
	}
	view, err := s.engine.InspectContainerInNetwork(ctx, a.ContainerName, app.NetworkName(a.Owner))
	if err != nil || view == nil || view.StartedAt == nil {
		return 0
	}
	return int64(model.Now().Sub(*view.StartedAt).Seconds())
}
