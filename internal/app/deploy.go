package app

import (
	"context"
	"fmt"
	"time"

	"deepapps/internal/build"
	"deepapps/internal/docker"
	"deepapps/internal/event"
	"deepapps/internal/model"
)

// DeployBuilt 用刚构建好的镜像部署应用（build.OnBuilt 的实现）。
//
// 它由 build worker 在构建成功后调用，属于「部署」的后半段：
// 起容器 → 健康检查 → 落地状态 → 发事件 → 裁剪。
// 任何一步失败都要保证不留下半成品容器。
func (s *Service) DeployBuilt(ctx context.Context, job build.Job) error {
	unlock := s.lock(job.AppID)
	defer unlock()

	a, err := dalGetByID(ctx, s.db, job.AppID)
	if err != nil {
		return err
	}

	image := build.ImageTag(job.AppID, job.Revision)
	startupMS, view, err := s.bringUp(ctx, a, image, job.Revision)
	if err != nil {
		// 构建成功但跑不起来：把版本与 app 都标失败，并发 app.crashed。
		s.markStartFailed(ctx, a, job.Revision, err)
		s.prune(ctx, a)
		return err
	}

	if err := s.markRunning(ctx, a, job.Revision, image); err != nil {
		return err
	}
	s.publish(ctx, a, job.Revision, event.TypeAppStarted, view, event.AppStartedDetail{
		Revision:  job.Revision,
		Health:    "ok",
		StartupMS: startupMS,
	})
	s.prune(ctx, a)
	return nil
}

// bringUp 保证「网络 + 卷 + 容器 + 健康」四件事都就绪，返回启动耗时与容器快照。
//
// 容器复用规则：
//   - 已有容器、镜像一致、当前未运行 → 直接 start（保留旧日志，最快）；
//   - 其余情况（镜像不一致 / 正在运行 / 不存在）→ 先停后删再重建。
//
// 这样 start/restart/rollback/deploy 四条路径共用同一段代码，
// 不会出现「某个路径忘了删旧容器」导致同名冲突的情况。
func (s *Service) bringUp(ctx context.Context, a *App, image string, revision uint32) (int64, *docker.ContainerView, error) {
	network := NetworkName(a.Owner)

	// 1) 每用户网络：不存在则创建。容器只能加入自己的网络。
	if err := s.engine.EnsureNetwork(ctx, network, NetworkLabels(a.Owner)); err != nil {
		return 0, nil, fmt.Errorf("准备用户网络 %s: %w", network, err)
	}
	// 2) 数据卷：删应用时一并删除，这里只保证存在。
	if err := s.engine.EnsureVolume(ctx, VolumeName(a.ID), VolumeLabels(a)); err != nil {
		return 0, nil, fmt.Errorf("准备数据卷: %w", err)
	}

	name := a.ContainerName
	if name == "" {
		name = ContainerName(a.ID)
	}

	reuse := false
	if view, err := s.engine.InspectContainer(ctx, name); err == nil && view != nil {
		if view.Image == image && !view.Running() {
			reuse = true
		} else {
			// 停掉旧容器再删。这里刻意用**短 grace**（forceStopGrace）：
			// 部署/回滚要求「秒级切换」，而多数精简镜像（busybox httpd、无信号处理的
			// 脚本应用）根本不响应 SIGTERM，用 10s 宽限会让每次切换白等 10 秒。
			// 数据在命名卷里，容器进程被强杀不影响数据。
			_ = s.engine.StopContainer(ctx, name, forceStopGrace)
			if err := s.engine.RemoveContainer(ctx, name); err != nil {
				return 0, nil, fmt.Errorf("删除旧容器: %w", err)
			}
		}
	} else if err != nil && !docker.IsNotFound(err) {
		return 0, nil, fmt.Errorf("查询容器 %s: %w", name, err)
	}

	if !reuse {
		spec := s.containerSpec(a, name, image, revision)
		if _, err := s.engine.CreateContainer(ctx, spec); err != nil {
			return 0, nil, fmt.Errorf("创建容器: %w", err)
		}
	}

	// 3) 启动并计时：startup_ms 是「从 start 到首次健康」的真实耗时。
	begin := model.Now()
	if err := s.engine.StartContainer(ctx, name); err != nil {
		return 0, nil, fmt.Errorf("启动容器: %w", err)
	}

	// 4) 健康检查：连不上或 5xx 都算失败，失败即清理。
	ip, err := s.waitHealthy(ctx, name, network, a.Port)
	if err != nil {
		return 0, nil, err
	}
	startupMS := model.Now().Sub(begin).Milliseconds()

	view, err := s.engine.InspectContainerInNetwork(ctx, name, network)
	if err != nil {
		return startupMS, &docker.ContainerView{Name: name, IP: ip, State: "running"}, nil
	}
	return startupMS, view, nil
}

// containerSpec 组装容器创建参数。
//
// 这里把「硬化参数」全部固化：内存/CPU/pids、cap-drop、no-new-privileges、
// 非 root 用户、tmpfs /tmp、不发布端口、只加入用户网络。
// 任何一个值都不来自调用方入参，调用方只能通过 memory_mb/cpu 影响数量级。
func (s *Service) containerSpec(a *App, name, image string, revision uint32) docker.ContainerSpec {
	return docker.ContainerSpec{
		Name:        name,
		Image:       image,
		Port:        a.Port,
		Env:         ContainerEnv(a),
		Labels:      Labels(a, revision),
		Network:     NetworkName(a.Owner),
		MemoryMB:    a.MemoryMB,
		CPUs:        a.CPU,
		PidsLimit:   s.cfg.Runtime.PidsLimit,
		Volume:      VolumeName(a.ID),
		StopTimeout: s.cfg.Runtime.StopTimeout,
	}
}

// waitHealthy 轮询容器健康状态，返回容器 IP。
//
// 判定标准：容器仍在 running，且 HTTP 返回 < 500（404 也算活——很多框架不注册根路径）。
// 总超时与轮询间隔都来自配置，默认 60s / 500ms。
func (s *Service) waitHealthy(ctx context.Context, name, network string, port int) (string, error) {
	deadline := time.Now().Add(s.cfg.Runtime.HealthTimeout)
	path := s.cfg.Runtime.HealthPath
	if path == "" {
		path = "/"
	}

	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}

		view, err := s.engine.InspectContainerInNetwork(ctx, name, network)
		if err != nil {
			return "", fmt.Errorf("健康检查时查询容器失败: %w", err)
		}
		// 容器没保持运行说明它启动即崩，不必等到超时。
		if view.State != "running" {
			return "", fmt.Errorf("容器未保持运行（state=%s exit_code=%d）", view.State, view.ExitCode)
		}
		// 通过注入的探测函数判断（生产是真实 HTTP，单测是恒真桩）。
		if view.IP != "" && s.probe(ctx, view.IP, port, path) {
			return view.IP, nil
		}

		if time.Now().After(deadline) {
			return "", fmt.Errorf("健康检查超时（%s，端口 %d%s）", s.cfg.Runtime.HealthTimeout, port, path)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(s.cfg.Runtime.HealthInterval):
		}
	}
}
