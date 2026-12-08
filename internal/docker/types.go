// Package docker 封装 Docker Engine API。
//
// 这是全项目**唯一**接触 Docker SDK 类型的包：业务层（internal/app、build、reconcile）
// 只依赖本文件里的领域 DTO 与 API 接口，SDK 升级的影响面被锁在这里。
//
// 设计取舍：API 接口定义在本包（adapter 自己的端口），而不是每个消费方各定义一遍。
// 理由是 4 个消费方需要完全相同的容器/镜像能力，重复定义只会产生 4 份漂移的接口；
// 而假引擎（fake.go）必须实现同一个接口，才能在没有 Docker 的开发机上跑单测。
package docker

import (
	"context"
	"time"
)

// ContainerSpec 是创建应用容器所需的全部参数。
// 所有字段都由 deepapps 自己算出来，**不接受调用方直接传入**——
// 调用方只能通过 kind/memory/cpu 等受限参数间接影响这里的取值。
type ContainerSpec struct {
	Name        string            // 容器名，形如 app-<ulid>，与 label 对应
	Image       string            // 镜像名，形如 deepapps/<app_id>:r<N>
	Port        int               // 容器内监听端口，同时写入 ExposedPorts 与 PORT 环境变量
	Env         []string          // 环境变量（KEY=VALUE），只由 deepapps 组装
	Labels      map[string]string // 标签，用于重启后按 label 对齐
	Network     string            // 只能是 dt-u<uid>，禁止 host/bridge 默认网络
	MemoryMB    int64             // 内存上限（MB），落到 --memory 与 --memory-swap
	CPUs        float64           // CPU 上限（核），落到 --cpus
	PidsLimit   int64             // pids 上限，固定 128
	Volume      string            // 数据卷名，挂到 /data；为空表示不挂卷
	StopTimeout time.Duration     // 停止宽限期
}

// ContainerView 是容器的只读快照，供 API 出参与对账使用。
type ContainerView struct {
	ID           string            // 容器 ID（短 ID 即可，这里保留完整 ID）
	Name         string            // 容器名（去掉前导 /）
	Image        string            // 使用的镜像
	State        string            // running / exited / created / paused / dead / restarting / unknown
	Status       string            // 人类可读状态，例如 "Up 2 minutes"
	IP           string            // 在指定网络内的 IPv4 地址，空表示未拿到
	StartedAt    *time.Time        // 启动时刻（UTC），未启动为 nil
	FinishedAt   *time.Time        // 结束时刻（UTC），未结束为 nil
	ExitCode     int               // 退出码，运行中为 0
	RestartCount int               // Docker 记录的重启次数
	Labels       map[string]string // 容器标签
}

// Running 判断容器是否处于运行态。
func (v *ContainerView) Running() bool { return v != nil && v.State == "running" }

// Label 读取一个标签值，缺失返回空串。
func (v *ContainerView) Label(key string) string {
	if v == nil || v.Labels == nil {
		return ""
	}
	return v.Labels[key]
}

// NetworkView 是网络的只读快照。
type NetworkView struct {
	Name       string            // 网络名，例如 dt-u42
	ID         string            // 网络 ID
	Driver     string            // 驱动，应用网络必须是 bridge
	Labels     map[string]string // 标签
	Containers int               // 当前接入的容器数，用于清理空网络
}

// Stats 是一次资源采样的结果。
type Stats struct {
	CPUPercent       float64   // 相对单核百分比（100 = 占满 1 核）
	MemoryBytes      uint64    // 当前内存占用（不含 page cache）
	MemoryLimitBytes uint64    // 内存上限
	NetRxBytes       uint64    // 网络累计接收字节（闲置判定依赖它的增量）
	NetTxBytes       uint64    // 网络累计发送字节
	PIDs             uint64    // 当前进程数
	SampledAt        time.Time // 采样时刻
}

// LogResult 是容器日志尾部。
type LogResult struct {
	Log       string // 文本日志（stdout + stderr 按时间合并）
	Bytes     int    // 字节数
	Truncated bool   // 是否因体积上限被截断
}

// BuildSpec 描述一次镜像构建。
type BuildSpec struct {
	Tag string // 目标镜像名 deepapps/<app>:r<N>
	// ContextDir 是构建上下文根目录（某版本的源码目录）。
	// 必须一起打包推给 daemon：`COPY . /app` 依赖它，只发 Dockerfile 会导致
	// 镜像里只有 Dockerfile 一个文件，容器起来后访问任何页面都是 404。
	ContextDir  string
	Dockerfile  string            // 由 deepapps 生成的 Dockerfile 文本
	NetworkMode string            // 构建期网络：bridge / none
	BuildArgs   map[string]string // 构建参数（GOFLAGS/GOPROXY 等）
	Timeout     time.Duration     // 整体超时；0 表示使用默认
	LogSink     func(line string) // 逐行接收构建日志（用于累积尾部），可为 nil
}

// BuildResult 是一次构建的结果。
type BuildResult struct {
	ImageID string // 镜像 ID（sha256:...），构建成功才有值
	LogTail string // 由 LogSink 累积得到的日志尾部
}

// API 是 deepapps 对 Docker 的全部依赖。
// 生产实现是 *Engine；测试与无 Docker 的开发机使用 *Fake。
type API interface {
	// Ping 检查 daemon 可达性。
	Ping(ctx context.Context) error
	// Close 释放客户端资源。
	Close() error

	// EnsureNetwork 保证用户网络存在（不存在则创建）。
	EnsureNetwork(ctx context.Context, name string, labels map[string]string) error
	// RemoveNetwork 删除网络；不存在视为成功。
	RemoveNetwork(ctx context.Context, name string) error
	// ListNetworks 列出全部网络。
	ListNetworks(ctx context.Context) ([]NetworkView, error)

	// EnsureVolume 保证数据卷存在。
	EnsureVolume(ctx context.Context, name string, labels map[string]string) error
	// RemoveVolume 删除数据卷；不存在视为成功。
	RemoveVolume(ctx context.Context, name string) error

	// CreateContainer 创建容器并返回容器 ID。
	CreateContainer(ctx context.Context, spec ContainerSpec) (string, error)
	// StartContainer 启动已存在的容器。
	StartContainer(ctx context.Context, name string) error
	// StopContainer 停止容器（保留容器本身）。
	StopContainer(ctx context.Context, name string, timeout time.Duration) error
	// RestartContainer 重启容器。
	RestartContainer(ctx context.Context, name string, timeout time.Duration) error
	// RemoveContainer 删除容器；不存在视为成功。
	RemoveContainer(ctx context.Context, name string) error
	// InspectContainer 查看容器；不存在返回 ErrNotFound。
	InspectContainer(ctx context.Context, name string) (*ContainerView, error)
	// InspectContainerInNetwork 与 InspectContainer 相同，但会从指定网络取地址。
	InspectContainerInNetwork(ctx context.Context, name, networkName string) (*ContainerView, error)
	// ListManagedContainers 列出带 deeptalk.managed=1 的全部容器（含已停止）。
	ListManagedContainers(ctx context.Context) ([]ContainerView, error)

	// ContainerLogs 读取容器日志尾部。
	ContainerLogs(ctx context.Context, name string, tail int) (*LogResult, error)
	// ContainerStats 采样一次资源占用；容器未运行返回 ErrNotRunning。
	ContainerStats(ctx context.Context, name string) (*Stats, error)

	// BuildImage 构建镜像。
	BuildImage(ctx context.Context, spec BuildSpec) (*BuildResult, error)
	// ImageExists 判断镜像是否存在。
	ImageExists(ctx context.Context, tag string) (bool, error)
	// ImageSize 返回镜像大小（字节），不存在返回 ErrNotFound。
	ImageSize(ctx context.Context, tag string) (int64, error)
	// RemoveImage 删除镜像；不存在视为成功。
	RemoveImage(ctx context.Context, tag string) error
}
