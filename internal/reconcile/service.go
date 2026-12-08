// Package reconcile 负责「Docker 实况」与「数据库记录」的对齐。
//
// 核心原则：**真实状态永远以 Docker 为准**，DB 只是可重建的索引。
// 因此这里没有任何内存状态参与判断——进程重启后，靠容器上的 label 重新认领全部应用。
package reconcile

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"deepapps/internal/app"
	"deepapps/internal/build"
	"deepapps/internal/config"
	"deepapps/internal/docker"
	"deepapps/internal/event"
	"deepapps/internal/model"
)

// Result 是一次对账的结果。
type Result struct {
	Adopted int `json:"adopted"` // 收养的容器数
	Updated int `json:"updated"` // 状态被修正的条数
	Missing int `json:"missing"` // 容器丢失被标记 failed 的条数
	Crashed int `json:"crashed"` // 判定崩溃循环并处理的条数
	// Recycled 由回收任务单独统计：对账本身不回收（避免一次请求里做太多 Docker 操作）。
	// 这里保留字段是为了让响应结构与 SPEC 3.13 一致。
	Recycled        int      `json:"recycled"`         // 本轮回收数（对账恒为 0）
	Interrupted     int      `json:"interrupted"`      // 中断态被收敛的条数
	NetworksCreated int      `json:"networks_created"` // 新建的用户网络数
	NetworksRemoved int      `json:"networks_removed"` // 清理的空网络数
	Errors          []string `json:"errors"`           // 非致命错误（对账不会因单个容器失败而中断）
	DurationMS      int64    `json:"duration_ms"`      // 耗时（毫秒）
}

// Service 执行周期与手动的对账。
type Service struct {
	cfg    *config.Config
	apps   *app.Service
	builds *build.Service
	engine docker.API
	logger *slog.Logger

	// running 是单飞锁：手动触发与周期任务共用一个对账进程。
	running sync.Mutex
	// initialized 标记「启动后的首次收敛」是否已做。
	initialized bool
}

// NewService 创建对账服务。
func NewService(cfg *config.Config, apps *app.Service, builds *build.Service, engine docker.API, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{cfg: cfg, apps: apps, builds: builds, engine: engine, logger: logger}
}

// Run 启动周期对账。
func (s *Service) Run(ctx context.Context) error {
	if !s.cfg.Reconcile.Enabled {
		s.logger.Info("对账已关闭（reconcile.enabled=false）")
		<-ctx.Done()
		return nil
	}

	// 启动时先对齐一次：把重启前遗留的 building/starting 收敛，并认领现有容器。
	if res, err := s.Once(ctx); err != nil {
		s.logger.Error("启动对账失败", "err", err)
	} else {
		s.logger.Info("启动对账完成", "adopted", res.Adopted, "updated", res.Updated,
			"missing", res.Missing, "interrupted", res.Interrupted)
	}

	interval := s.cfg.Reconcile.Interval
	if interval <= 0 {
		interval = 60 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if res, err := s.Once(ctx); err != nil {
				s.logger.Error("周期对账失败", "err", err)
			} else if res.Adopted+res.Updated+res.Missing+res.Crashed > 0 {
				s.logger.Info("周期对账完成了修正",
					"adopted", res.Adopted, "updated", res.Updated,
					"missing", res.Missing, "crashed", res.Crashed)
			}
		}
	}
}

// Once 执行一次全量对账。
func (s *Service) Once(ctx context.Context) (*Result, error) {
	// 单飞：已有对账在跑时直接返回带说明的空结果，而不是排队等待。
	if !s.running.TryLock() {
		return &Result{Errors: []string{"reconcile already running"}}, nil
	}
	defer s.running.Unlock()

	begin := model.Now()
	res := &Result{Errors: []string{}}

	// 1) 首次运行：收敛中断态。只做一次，之后每次重启进程都会重新做。
	if !s.initialized {
		s.initialized = true
		if n, err := s.apps.ConverInterrupted(ctx, "interrupted by restart"); err != nil {
			res.Errors = append(res.Errors, "收敛应用中断态失败: "+err.Error())
		} else {
			res.Interrupted = int(n)
		}
		if n, err := s.builds.InterruptBuilding(ctx, "interrupted by restart"); err != nil {
			res.Errors = append(res.Errors, "收敛构建中断态失败: "+err.Error())
		} else if n > 0 {
			s.logger.Info("收敛遗留构建", "count", n)
		}
	}

	// 2) 取 Docker 实况：只认带 deeptalk.managed=1 的容器，别的一概不碰。
	containers, err := s.engine.ListManagedContainers(ctx)
	if err != nil {
		return nil, err
	}
	byApp := make(map[string]*docker.ContainerView, len(containers))
	for i := range containers {
		c := containers[i]
		appID := c.Labels[docker.LabelApp]
		if appID == "" {
			continue
		}
		byApp[appID] = &c
	}

	// 3) 逐个应用对齐。
	list, err := s.apps.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	known := make(map[string]bool, len(list))
	for i := range list {
		a := &list[i]
		known[a.ID] = true
		s.reconcileApp(ctx, a, byApp[a.ID], res)
	}

	// 4) 收养：有 label 但库里没有 → 插入记录（M1 验收项）。
	if s.cfg.Reconcile.AdoptUnknownContainers {
		for appID, c := range byApp {
			if known[appID] {
				continue
			}
			if _, err := s.apps.Adopt(ctx, c.Labels); err != nil {
				res.Errors = append(res.Errors, "收养 "+appID+" 失败: "+err.Error())
				continue
			}
			res.Adopted++
		}
	}

	// 5) 网络：有应用的 owner 保证网络存在；没人用的空网络清理掉。
	s.reconcileNetworks(ctx, res)

	res.DurationMS = model.Now().Sub(begin).Milliseconds()
	return res, nil
}

// reconcileApp 对齐单个应用的状态。
func (s *Service) reconcileApp(ctx context.Context, a *app.App, view *docker.ContainerView, res *Result) {
	// 容器不存在：只有「应该存在」的状态才需要处理。
	if view == nil {
		switch a.Status {
		case app.StatusRunning, app.StatusStarting:
			if err := s.apps.MarkCrashed(ctx, a, event.ReasonContainerGone, 0, ""); err != nil {
				res.Errors = append(res.Errors, "标记容器丢失失败 "+a.ID+": "+err.Error())
				return
			}
			res.Missing++
		}
		return
	}

	// Docker 在跑但库里不是 running：以 Docker 为准修正（不发事件，避免事件风暴）。
	if view.Running() {
		if a.Status != app.StatusRunning {
			if err := s.apps.FixStatus(ctx, a, app.StatusRunning); err != nil {
				res.Errors = append(res.Errors, "修正状态失败 "+a.ID+": "+err.Error())
				return
			}
			res.Updated++
			return
		}
		// 运行中但重启次数超阈值：判定崩溃循环，停掉并标 failed。
		if s.crashLoop(view) {
			if err := s.apps.MarkCrashed(ctx, a, event.ReasonCrashLoop, view.ExitCode, ""); err != nil {
				res.Errors = append(res.Errors, "处理崩溃循环失败 "+a.ID+": "+err.Error())
				return
			}
			res.Crashed++
		}
		return
	}

	// 容器已退出：exit 0 视为「应用自己正常结束」，其余交给 Docker 重启策略。
	if view.State == "exited" || view.State == "dead" {
		if a.Status != app.StatusRunning {
			return
		}
		if view.ExitCode == 0 {
			if err := s.apps.MarkExited(ctx, a, view.ExitCode); err != nil {
				res.Errors = append(res.Errors, "处理正常退出失败 "+a.ID+": "+err.Error())
				return
			}
			res.Updated++
			return
		}
		// 非零退出：Docker 会重启；只有反复重启才算崩溃循环。
		if s.crashLoop(view) {
			if err := s.apps.MarkCrashed(ctx, a, event.ReasonCrashLoop, view.ExitCode, ""); err != nil {
				res.Errors = append(res.Errors, "处理崩溃循环失败 "+a.ID+": "+err.Error())
				return
			}
			res.Crashed++
		}
	}
}

// crashLoop 判断是否达到崩溃循环阈值。
// 用 RestartCount 作为代理指标：Docker 的 reboot 次数就是「反复起不来」的直接证据。
func (s *Service) crashLoop(view *docker.ContainerView) bool {
	threshold := s.cfg.Runtime.CrashLoopCount
	if threshold <= 0 {
		threshold = 5
	}
	return view.RestartCount >= threshold
}

// reconcileNetworks 保证「有应用的用户有网络」，并清理没人用的空网络。
func (s *Service) reconcileNetworks(ctx context.Context, res *Result) {
	list, err := s.engine.ListNetworks(ctx)
	if err != nil {
		res.Errors = append(res.Errors, "列出网络失败: "+err.Error())
		return
	}
	existing := make(map[string]docker.NetworkView, len(list))
	for _, n := range list {
		existing[n.Name] = n
	}

	apps, err := s.apps.ListAll(ctx)
	if err != nil {
		res.Errors = append(res.Errors, "列出应用失败: "+err.Error())
		return
	}
	owners := make(map[uint64]bool, len(apps))
	for i := range apps {
		owners[apps[i].Owner] = true
	}

	// 有应用但没网络 → 建（正常情况下部署时会建，这里兜底）。
	for owner := range owners {
		name := app.NetworkName(owner)
		if _, ok := existing[name]; ok {
			continue
		}
		if err := s.engine.EnsureNetwork(ctx, name, app.NetworkLabels(owner)); err != nil {
			res.Errors = append(res.Errors, "创建网络 "+name+" 失败: "+err.Error())
			continue
		}
		res.NetworksCreated++
	}

	// 没有应用、也没有容器的用户网络 → 删。
	for name, n := range existing {
		owner, ok := app.ParseOwnerNetwork(name)
		if !ok {
			continue
		}
		if owners[owner] || n.Containers > 0 {
			continue
		}
		if err := s.engine.RemoveNetwork(ctx, name); err != nil {
			res.Errors = append(res.Errors, "清理网络 "+name+" 失败: "+err.Error())
			continue
		}
		res.NetworksRemoved++
	}
}
