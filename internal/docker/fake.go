package docker

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Fake 是 API 的内存实现。
//
// 存在的理由很实际：开发机与 CI 上都没有 Docker daemon（没有 /var/run/docker.sock），
// 而状态机、保留策略、对账收养全都可以在不碰真 daemon 的前提下验证。
// 它不是 mock 框架，只是一个行为足够真实的替身：容器有状态、镜像有大小、网络有接入数。
type Fake struct {
	mu sync.Mutex

	// Containers 是容器名 → 视图；对外返回副本，避免测试之间互相污染。
	Containers map[string]*ContainerView
	// Images 是镜像 tag → 大小（字节）。
	Images map[string]int64
	// Networks 是网络名 → 视图。
	Networks map[string]NetworkView
	// Volumes 是卷名集合。
	Volumes map[string]bool
	// Logs 是容器名 → 日志文本，ContainerLogs 直接返回它。
	Logs map[string]string
	// StatsValue 是 ContainerStats 的返回值；nil 表示返回全零。
	StatsValue *Stats
	// BuildErr 非 nil 时 BuildImage 直接失败，用于测试失败路径。
	BuildErr error
	// PingErr 非 nil 时 Ping 失败，用于测试 daemon 不可用。
	PingErr error
	// Calls 记录方法调用次数，便于断言「没有多删/多建」。
	Calls map[string]int
	// NextIP 是分配容器地址的自增尾号。
	NextIP int
}

// 编译期断言：*Fake 必须实现 API。
var _ API = (*Fake)(nil)

// NewFake 创建一个空的假引擎。
func NewFake() *Fake {
	return &Fake{
		Containers: map[string]*ContainerView{},
		Images:     map[string]int64{},
		Networks:   map[string]NetworkView{},
		Volumes:    map[string]bool{},
		Logs:       map[string]string{},
		Calls:      map[string]int{},
		NextIP:     10,
	}
}

// count 记录一次调用；调用方必须已持有锁。
func (f *Fake) count(op string) {
	if f.Calls == nil {
		f.Calls = map[string]int{}
	}
	f.Calls[op]++
}

// CallCount 返回某方法的调用次数；测试用来断言幂等与裁剪行为。
func (f *Fake) CallCount(op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Calls[op]
}

// Ping 模拟 daemon 可达性检查。
func (f *Fake) Ping(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("Ping")
	return f.PingErr
}

// Close 假引擎无需释放资源。
func (f *Fake) Close() error { return nil }

// EnsureNetwork 在假引擎里就是「集合里加一项」。
func (f *Fake) EnsureNetwork(_ context.Context, name string, labels map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("EnsureNetwork")
	if _, ok := f.Networks[name]; ok {
		return nil
	}
	f.Networks[name] = NetworkView{Name: name, ID: "net-" + name, Driver: "bridge", Labels: labels}
	return nil
}

// RemoveNetwork 删除网络。
func (f *Fake) RemoveNetwork(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("RemoveNetwork")
	delete(f.Networks, name)
	return nil
}

// ListNetworks 返回全部网络（按名字排序，保证断言稳定）。
func (f *Fake) ListNetworks(_ context.Context) ([]NetworkView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("ListNetworks")
	out := make([]NetworkView, 0, len(f.Networks))
	for _, n := range f.Networks {
		copied := n
		copied.Containers = f.networkContainers(n.Name)
		out = append(out, copied)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// networkContainers 统计某个应用网络上的容器数。
// 假引擎不单独记录网络归属，用 owner 反推：dt-u<uid> 上的容器必然是同一 owner 的。
func (f *Fake) networkContainers(name string) int {
	owner := strings.TrimPrefix(name, "dt-u")
	if owner == name {
		return 0
	}
	n := 0
	for _, c := range f.Containers {
		if c.Labels[LabelOwner] == owner {
			n++
		}
	}
	return n
}

// EnsureVolume 创建数据卷。
func (f *Fake) EnsureVolume(_ context.Context, name string, _ map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("EnsureVolume")
	if name != "" {
		f.Volumes[name] = true
	}
	return nil
}

// RemoveVolume 删除数据卷。
func (f *Fake) RemoveVolume(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("RemoveVolume")
	delete(f.Volumes, name)
	return nil
}

// CreateContainer 创建容器（状态为 created）。
func (f *Fake) CreateContainer(_ context.Context, spec ContainerSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("CreateContainer")
	if spec.Name == "" || spec.Image == "" || spec.Network == "" {
		return "", fmt.Errorf("%w: 参数不完整", ErrConflict)
	}
	if _, ok := f.Containers[spec.Name]; ok {
		return "", fmt.Errorf("%w: 容器已存在 %s", ErrConflict, spec.Name)
	}
	f.NextIP++
	labels := map[string]string{}
	for k, v := range spec.Labels {
		labels[k] = v
	}
	f.Containers[spec.Name] = &ContainerView{
		ID:     "ctr-" + spec.Name,
		Name:   spec.Name,
		Image:  spec.Image,
		State:  "created",
		Status: "Created",
		IP:     fmt.Sprintf("172.28.0.%d", f.NextIP),
		Labels: labels,
	}
	return "ctr-" + spec.Name, nil
}

// StartContainer 启动容器。
func (f *Fake) StartContainer(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("StartContainer")
	c, ok := f.Containers[name]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	now := time.Now().UTC()
	c.State = "running"
	c.Status = "Up"
	c.StartedAt = &now
	return nil
}

// StopContainer 停止容器（保留容器本身）。
func (f *Fake) StopContainer(_ context.Context, name string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("StopContainer")
	c, ok := f.Containers[name]
	if !ok {
		return nil
	}
	now := time.Now().UTC()
	c.State = "exited"
	c.Status = "Exited (0)"
	c.FinishedAt = &now
	return nil
}

// RestartContainer 重启容器。
func (f *Fake) RestartContainer(_ context.Context, name string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("RestartContainer")
	c, ok := f.Containers[name]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	c.RestartCount++
	c.State = "running"
	c.Status = "Up"
	now := time.Now().UTC()
	c.StartedAt = &now
	return nil
}

// RemoveContainer 删除容器。
func (f *Fake) RemoveContainer(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("RemoveContainer")
	delete(f.Containers, name)
	delete(f.Logs, name)
	return nil
}

// InspectContainer 查看容器。
func (f *Fake) InspectContainer(ctx context.Context, name string) (*ContainerView, error) {
	return f.InspectContainerInNetwork(ctx, name, "")
}

// InspectContainerInNetwork 查看容器（假引擎不区分网络，直接返回记录）。
func (f *Fake) InspectContainerInNetwork(_ context.Context, name, _ string) (*ContainerView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("InspectContainer")
	c, ok := f.Containers[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	copied := *c
	return &copied, nil
}

// ListManagedContainers 返回全部假容器（登记进来的本身就都是受管容器）。
func (f *Fake) ListManagedContainers(_ context.Context) ([]ContainerView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("ListManagedContainers")
	out := make([]ContainerView, 0, len(f.Containers))
	for _, c := range f.Containers {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ContainerLogs 返回预置日志，并按 tail 截取尾部行。
func (f *Fake) ContainerLogs(_ context.Context, name string, tail int) (*LogResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("ContainerLogs")
	if _, ok := f.Containers[name]; !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	text := strings.TrimSuffix(f.Logs[name], "\n")
	if text == "" {
		return &LogResult{}, nil
	}
	lines := strings.Split(text, "\n")
	if tail > 0 && len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	out := strings.Join(lines, "\n") + "\n"
	return &LogResult{Log: out, Bytes: len(out)}, nil
}

// ContainerStats 返回预置采样值。
func (f *Fake) ContainerStats(_ context.Context, name string) (*Stats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("ContainerStats")
	c, ok := f.Containers[name]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	if c.State != "running" {
		return nil, ErrNotRunning
	}
	if f.StatsValue != nil {
		copied := *f.StatsValue
		return &copied, nil
	}
	return &Stats{SampledAt: time.Now().UTC()}, nil
}

// BuildImage 模拟构建：登记镜像并把日志喂给 LogSink。
func (f *Fake) BuildImage(_ context.Context, spec BuildSpec) (*BuildResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("BuildImage")
	if spec.LogSink != nil {
		spec.LogSink("Step 1/5 : FROM alpine:3.20\n")
	}
	if f.BuildErr != nil {
		return &BuildResult{LogTail: "Step 1/5 : FROM alpine:3.20\n"}, f.BuildErr
	}
	f.Images[spec.Tag] = 8 << 20
	return &BuildResult{ImageID: "sha256:fake", LogTail: "Successfully built\n"}, nil
}

// ImageExists 判断镜像是否存在。
func (f *Fake) ImageExists(_ context.Context, tag string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("ImageExists")
	_, ok := f.Images[tag]
	return ok, nil
}

// ImageSize 返回镜像大小。
func (f *Fake) ImageSize(_ context.Context, tag string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("ImageSize")
	size, ok := f.Images[tag]
	if !ok {
		return 0, fmt.Errorf("%w: %s", ErrNotFound, tag)
	}
	return size, nil
}

// RemoveImage 删除镜像。
func (f *Fake) RemoveImage(_ context.Context, tag string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count("RemoveImage")
	delete(f.Images, tag)
	return nil
}
