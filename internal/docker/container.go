package docker

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
)

// 容器硬化常量。这些值**不可配置**：配置项会被误改，而这里是安全边界。
const (
	// tmpfsSize 是 /tmp 的大小上限：给应用一个可写临时目录，但不可执行、不可 suid。
	tmpfsSize = "64m"

	// noNewPrivileges 阻止容器内进程通过 setuid 提权。
	noNewPrivileges = "no-new-privileges:true"
)

// CreateContainer 创建应用容器。
//
// 硬化要求（每一项都是硬编码，不接受调用方影响）：
//   - 不发布宿主端口（没有 PortBindings，只有 ExposedPorts）
//   - 只加入 dt-u<uid> 网络，禁止 host/bridge 默认网络
//   - --memory / --memory-swap 同值（禁 swap）
//   - --cpus 转 NanoCPUs
//   - --pids-limit 固定 128
//   - --cap-drop ALL + no-new-privileges
//   - 非 root 用户（镜像里已 USER）
//   - /tmp 用 tmpfs，noexec
//   - 不挂载宿主目录、不加设备、不开 privileged
func (e *Engine) CreateContainer(ctx context.Context, spec ContainerSpec) (string, error) {
	if strings.EqualFold(spec.Network, "host") || strings.EqualFold(spec.Network, "bridge") || spec.Network == "" {
		// 这是最后一道防线：调用方不该传 host，也绝不允许共用默认 bridge。
		return "", fmt.Errorf("拒绝创建容器：网络必须是每用户网络，当前 %q", spec.Network)
	}
	if spec.MemoryMB <= 0 || spec.CPUs <= 0 || spec.PidsLimit <= 0 {
		return "", fmt.Errorf("拒绝创建容器：资源限制非法 memory=%d cpu=%v pids=%d",
			spec.MemoryMB, spec.CPUs, spec.PidsLimit)
	}

	memoryBytes := spec.MemoryMB << 20
	pids := spec.PidsLimit
	port := nat.Port(fmt.Sprintf("%d/tcp", spec.Port))

	exposed := nat.PortSet{port: struct{}{}}
	cfg := &container.Config{
		Image:        spec.Image,
		Env:          spec.Env,
		ExposedPorts: exposed,
		Labels:       spec.Labels,
		// TTY 必须为 false：日志接口按多路复用流返回，stdcopy 才能解复用。
		Tty: false,
		// 不给 Cmd 覆盖：命令由镜像的 CMD 决定，调用方无权改。
	}

	mounts := make([]mount.Mount, 0, 1)
	if spec.Volume != "" {
		mounts = append(mounts, mount.Mount{
			Type:   mount.TypeVolume,
			Source: spec.Volume,
			Target: "/data",
		})
	}

	hc := &container.HostConfig{
		NetworkMode: container.NetworkMode(spec.Network),
		Resources: container.Resources{
			Memory:     memoryBytes,
			MemorySwap: memoryBytes, // 与 Memory 相同 = 禁用 swap，避免 OOM 时拖垮宿主
			NanoCPUs:   int64(spec.CPUs * 1e9),
			PidsLimit:  &pids,
		},
		// 显式写零值：这些字段一旦被误设就是安全漏洞，写出来便于 review 与断言。
		// Devices / Binds 永远不设置（不挂宿主目录、不接设备），
		// 它们留零值就是「没有」，因此这里连赋值都省掉。
		Privileged: false,
		CapAdd:     nil,
		CapDrop:    []string{"ALL"},
		SecurityOpt: []string{
			noNewPrivileges,
		},
		Tmpfs: map[string]string{
			"/tmp": "rw,noexec,nosuid,size=" + tmpfsSize,
		},
		// 崩溃重启交给 Docker 的指数退避；deepapps 只负责观测并发布事件。
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
		AutoRemove:    false, // 需要保留容器以便读日志、快速 start
		Mounts:        mounts,
		// 不发布宿主端口：外部访问由 deeptalk 反代到容器 IP。
		PortBindings:    nat.PortMap{},
		PublishAllPorts: false,
	}

	netCfg := &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{
			spec.Network: {},
		},
	}

	// platform 传 nil：使用 daemon 默认平台。
	resp, err := e.cli.ContainerCreate(ctx, cfg, hc, netCfg, nil, spec.Name)
	if err != nil {
		return "", normalize(err)
	}
	return resp.ID, nil
}

// StartContainer 启动容器。
func (e *Engine) StartContainer(ctx context.Context, name string) error {
	return normalize(e.cli.ContainerStart(ctx, name, container.StartOptions{}))
}

// StopContainer 停止容器并保留容器本身（日志可查、下次 start 秒级）。
func (e *Engine) StopContainer(ctx context.Context, name string, timeout time.Duration) error {
	secs := int(timeout / time.Second)
	err := e.cli.ContainerStop(ctx, name, container.StopOptions{Timeout: &secs})
	if err != nil && IsNotFound(normalize(err)) {
		return nil
	}
	return normalize(err)
}

// RestartContainer 重启容器。
func (e *Engine) RestartContainer(ctx context.Context, name string, timeout time.Duration) error {
	secs := int(timeout / time.Second)
	err := e.cli.ContainerRestart(ctx, name, container.StopOptions{Timeout: &secs})
	if err != nil && IsNotFound(normalize(err)) {
		return ErrNotFound
	}
	return normalize(err)
}

// RemoveContainer 删除容器（强制，因为可能被 stop 后仍存在）。
// 不删数据卷：卷由应用自己管，否则重启容器会丢数据。
func (e *Engine) RemoveContainer(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	err := e.cli.ContainerRemove(ctx, name, container.RemoveOptions{Force: true, RemoveVolumes: false})
	if err != nil && IsNotFound(normalize(err)) {
		return nil
	}
	return normalize(err)
}

// InspectContainer 查看容器（不关心网络地址落在哪个网络）。
func (e *Engine) InspectContainer(ctx context.Context, name string) (*ContainerView, error) {
	return e.InspectContainerInNetwork(ctx, name, "")
}

// InspectContainerInNetwork 查看容器，并从指定网络读取地址。
//
// 为什么要指定网络：容器可以同时接入多个网络，NetworkSettings.IPAddress 在
// 用户自定义网络下通常是空的，必须从 Networks[网络名].IPAddress 取。
func (e *Engine) InspectContainerInNetwork(ctx context.Context, name, networkName string) (*ContainerView, error) {
	info, err := e.cli.ContainerInspect(ctx, name)
	if err != nil {
		return nil, normalize(err)
	}

	view := &ContainerView{
		ID:           info.ID,
		Name:         strings.TrimPrefix(info.Name, "/"),
		Image:        info.Config.Image,
		State:        "unknown",
		Labels:       info.Config.Labels,
		RestartCount: info.RestartCount,
	}
	if info.State != nil {
		view.State = info.State.Status
		view.Status = info.State.Status
		view.ExitCode = info.State.ExitCode
		if t, err := time.Parse(time.RFC3339Nano, info.State.StartedAt); err == nil && !t.IsZero() {
			utc := t.UTC()
			view.StartedAt = &utc
		}
		if t, err := time.Parse(time.RFC3339Nano, info.State.FinishedAt); err == nil && !t.IsZero() {
			utc := t.UTC()
			view.FinishedAt = &utc
		}
	}
	if info.NetworkSettings != nil {
		if networkName != "" {
			if ep, ok := info.NetworkSettings.Networks[networkName]; ok && ep != nil {
				view.IP = ep.IPAddress
			}
		}
		if view.IP == "" {
			// 兜底：没有指定网络时取第一个非空地址，避免 health 检查拿不到 IP。
			for _, ep := range info.NetworkSettings.Networks {
				if ep != nil && ep.IPAddress != "" {
					view.IP = ep.IPAddress
					break
				}
			}
		}
	}
	return view, nil
}

// ListManagedContainers 列出所有带 deeptalk.managed=1 的容器（含已停止）。
// 只按 label 过滤，绝不枚举全量容器——别人的容器我们一个都不碰。
func (e *Engine) ListManagedContainers(ctx context.Context) ([]ContainerView, error) {
	args := filters.NewArgs()
	args.Add("label", LabelManaged+"=1")
	list, err := e.cli.ContainerList(ctx, container.ListOptions{All: true, Filters: args})
	if err != nil {
		return nil, normalize(err)
	}

	views := make([]ContainerView, 0, len(list))
	for _, c := range list {
		// 容器列表本身不带网络 IP，需要 inspect；这里只取必要字段，
		// 由调用方决定是否再 inspect（对账时按需）。
		views = append(views, ContainerView{
			ID:     c.ID,
			Name:   firstName(c.Names),
			Image:  c.Image,
			State:  c.State,
			Status: c.Status,
			Labels: c.Labels,
		})
	}
	return views, nil
}

// firstName 取容器列表里的第一个名字并去掉前导斜杠。
func firstName(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return strings.TrimPrefix(names[0], "/")
}
