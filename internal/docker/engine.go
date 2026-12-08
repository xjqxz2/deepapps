package docker

import (
	"context"
	"fmt"

	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
)

// Engine 是基于官方 SDK 的 Engine API 实现。
// 它只做「调用 + 归一化错误 + 领域 DTO 转换」，不含任何业务判断。
type Engine struct {
	cli *client.Client // Docker 官方客户端；全进程只创建一个
}

// 编译期断言：*Engine 必须实现 API。
var _ API = (*Engine)(nil)

// New 创建引擎客户端。
// host 形如 unix:///var/run/docker.sock；negotiate=true 时与 daemon 协商 API 版本
// （目标机 Docker 版本可能高于 SDK 自带版本，协商可以避免 400 version too new）。
func New(host string, negotiate bool) (*Engine, error) {
	opts := []client.Opt{client.WithHost(host)}
	if negotiate {
		opts = append(opts, client.WithAPIVersionNegotiation())
	}
	cli, err := client.NewClientWithOpts(opts...)
	if err != nil {
		return nil, fmt.Errorf("创建 Docker 客户端: %w", err)
	}
	return &Engine{cli: cli}, nil
}

// Ping 检查 daemon 可达性；启动时用它决定是否容忍「Docker 暂不可用」。
func (e *Engine) Ping(ctx context.Context) error {
	_, err := e.cli.Ping(ctx)
	return normalize(err)
}

// Close 释放底层连接。
func (e *Engine) Close() error {
	if e.cli == nil {
		return nil
	}
	return e.cli.Close()
}

// EnsureNetwork 保证用户网络存在。
//
// 语义：不存在 → 创建；已存在且 driver 正确 → 成功；已存在但 driver 不对 → 报错，
// 因为擅自删除别人建的网络（比如被改成 host）风险更大，宁可让部署失败并报警。
func (e *Engine) EnsureNetwork(ctx context.Context, name string, labels map[string]string) error {
	if name == "" {
		return fmt.Errorf("网络名不能为空")
	}
	info, err := e.cli.NetworkInspect(ctx, name, network.InspectOptions{})
	if err == nil {
		if info.Driver != "" && info.Driver != "bridge" {
			return fmt.Errorf("网络 %s 的驱动是 %s，期望 bridge（拒绝自动重建）", name, info.Driver)
		}
		return nil
	}
	if !IsNotFound(normalize(err)) {
		return normalize(err)
	}

	enableIPv6 := false
	_, err = e.cli.NetworkCreate(ctx, name, network.CreateOptions{
		Driver:     "bridge",
		Labels:     labels,
		EnableIPv6: &enableIPv6,
	})
	if err != nil {
		// 并发创建时的竞态：另一方已经建好，再看一次即可。
		if IsConflict(normalize(err)) {
			if _, inspectErr := e.cli.NetworkInspect(ctx, name, network.InspectOptions{}); inspectErr == nil {
				return nil
			}
		}
		return normalize(err)
	}
	return nil
}

// RemoveNetwork 删除网络；不存在视为成功，供对齐任务清理空网络。
func (e *Engine) RemoveNetwork(ctx context.Context, name string) error {
	err := e.cli.NetworkRemove(ctx, name)
	if err != nil && IsNotFound(normalize(err)) {
		return nil
	}
	return normalize(err)
}

// ListNetworks 列出全部网络。
func (e *Engine) ListNetworks(ctx context.Context) ([]NetworkView, error) {
	list, err := e.cli.NetworkList(ctx, network.ListOptions{})
	if err != nil {
		return nil, normalize(err)
	}
	views := make([]NetworkView, 0, len(list))
	for _, n := range list {
		views = append(views, NetworkView{
			Name:       n.Name,
			ID:         n.ID,
			Driver:     n.Driver,
			Labels:     n.Labels,
			Containers: len(n.Containers),
		})
	}
	return views, nil
}

// EnsureVolume 保证数据卷存在。
func (e *Engine) EnsureVolume(ctx context.Context, name string, labels map[string]string) error {
	if name == "" {
		return fmt.Errorf("卷名不能为空")
	}
	_, err := e.cli.VolumeCreate(ctx, volume.CreateOptions{Name: name, Labels: labels})
	return normalize(err)
}

// RemoveVolume 删除数据卷；不存在视为成功。
// force=true 是因为应用被停止后可能仍有已删除容器的匿名引用缓存。
func (e *Engine) RemoveVolume(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	err := e.cli.VolumeRemove(ctx, name, true)
	if err != nil && IsNotFound(normalize(err)) {
		return nil
	}
	return normalize(err)
}

// ServerVersion 返回 daemon 版本，仅用于启动日志与排障。
func (e *Engine) ServerVersion(ctx context.Context) (string, error) {
	info, err := e.cli.ServerVersion(ctx)
	if err != nil {
		return "", normalize(err)
	}
	return info.Version, nil
}
