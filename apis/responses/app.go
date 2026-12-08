package responses

import (
	"time"

	"deepapps/internal/app"
	"deepapps/internal/build"
	"deepapps/internal/docker"
)

// formatTime 把 UTC 时间转成配置时区的 RFC3339；nil 返回 nil（JSON 里就是 null）。
func formatTime(t *time.Time, loc *time.Location) *string {
	if t == nil {
		return nil
	}
	out := t.UTC().In(loc).Format(time.RFC3339)
	return &out
}

// formatTimeValue 与 formatTime 相同，但接受值类型（用于必填时间字段）。
func formatTimeValue(t time.Time, loc *time.Location) string {
	return t.UTC().In(loc).Format(time.RFC3339)
}

// AppResponse 是应用的基础字段（列表项与详情共用）。
type AppResponse struct {
	ID            string  `json:"id"`             // app_ + ULID
	Owner         uint64  `json:"owner"`          // 属主用户 ID
	Name          string  `json:"name"`           // 展示名
	Slug          string  `json:"slug"`           // URL 片段
	Kind          string  `json:"kind"`           // static / node / python / go
	Status        string  `json:"status"`         // 见状态机
	Revision      uint32  `json:"revision"`       // 当前版本号，0 = 未构建
	Image         string  `json:"image"`          // 当前镜像名
	ContainerName string  `json:"container_name"` // 容器名（固定）
	Port          int     `json:"port"`           // 容器内端口
	MemoryMB      int64   `json:"memory_mb"`      // 内存上限
	CPU           float64 `json:"cpu"`            // CPU 上限（核）
	TTLSeconds    int     `json:"ttl_seconds"`    // TTL 秒数，0 = 不过期
	ExpiresAt     *string `json:"expires_at"`     // 到期时刻
	LastAccessAt  *string `json:"last_access_at"` // 最近活动时刻
	LastError     string  `json:"last_error"`     // 最近失败原因
	CreatedAt     string  `json:"created_at"`     // 创建时间
	UpdatedAt     string  `json:"updated_at"`     // 更新时间
}

// NewAppResponse 把模型转换成出参。
func NewAppResponse(a *app.App, loc *time.Location) AppResponse {
	if a == nil {
		return AppResponse{}
	}
	return AppResponse{
		ID:            a.ID,
		Owner:         a.Owner,
		Name:          a.Name,
		Slug:          a.Slug,
		Kind:          a.Kind,
		Status:        a.Status,
		Revision:      a.Revision,
		Image:         a.Image,
		ContainerName: a.ContainerName,
		Port:          a.Port,
		MemoryMB:      a.MemoryMB,
		CPU:           a.CPU,
		TTLSeconds:    a.TTLSeconds,
		ExpiresAt:     formatTime(a.ExpiresAt, loc),
		LastAccessAt:  formatTime(a.LastAccessAt, loc),
		LastError:     a.LastError,
		CreatedAt:     formatTimeValue(a.CreatedAt, loc),
		UpdatedAt:     formatTimeValue(a.UpdatedAt, loc),
	}
}

// ContainerView 是容器实况。
// 拿不到容器时整体为 null，调用方据此判断「应用存在但容器没了」。
type ContainerView struct {
	Name          string  `json:"name"`           // 容器名
	ID            string  `json:"id"`             // 容器 ID
	State         string  `json:"state"`          // running / exited / created / paused / dead / unknown
	Status        string  `json:"status"`         // 人类可读状态
	Health        string  `json:"health"`         // ok / unknown（deepapps 不做周期探活，见 SPEC 6.5）
	IP            string  `json:"ip"`             // 在 dt-u<uid> 网络内的地址
	Port          int     `json:"port"`           // 容器内端口
	StartedAt     *string `json:"started_at"`     // 启动时刻
	UptimeSeconds int64   `json:"uptime_seconds"` // 已运行秒数
	RestartCount  int     `json:"restart_count"`  // Docker 记录的重启次数
	ExitCode      int     `json:"exit_code"`      // 退出码
}

// NewContainerView 把容器快照转换成出参。
func NewContainerView(v *docker.ContainerView, port int, loc *time.Location) *ContainerView {
	if v == nil {
		return nil
	}
	health := "unknown"
	if v.State == "running" {
		health = "ok"
	}
	uptime := int64(0)
	if v.State == "running" && v.StartedAt != nil {
		uptime = int64(time.Since(*v.StartedAt).Seconds())
		if uptime < 0 {
			uptime = 0
		}
	}
	return &ContainerView{
		Name:          v.Name,
		ID:            v.ID,
		State:         v.State,
		Status:        v.Status,
		Health:        health,
		IP:            v.IP,
		Port:          port,
		StartedAt:     formatTime(v.StartedAt, loc),
		UptimeSeconds: uptime,
		RestartCount:  v.RestartCount,
		ExitCode:      v.ExitCode,
	}
}

// StatsView 是一次资源采样。
type StatsView struct {
	CPUPercent       float64 `json:"cpu_percent"`        // 相对单核百分比（100 = 占满 1 核）
	MemoryBytes      uint64  `json:"memory_bytes"`       // 当前内存占用
	MemoryLimitBytes uint64  `json:"memory_limit_bytes"` // 内存上限
	NetRxBytes       uint64  `json:"net_rx_bytes"`       // 网络累计接收
	NetTxBytes       uint64  `json:"net_tx_bytes"`       // 网络累计发送
	PIDs             uint64  `json:"pids"`               // 当前进程数
	SampledAt        string  `json:"sampled_at"`         // 采样时刻
}

// NewStatsView 把采样结果转换成出参；nil 表示未运行或采样超时。
func NewStatsView(s *docker.Stats, loc *time.Location) *StatsView {
	if s == nil {
		return nil
	}
	return &StatsView{
		CPUPercent:       s.CPUPercent,
		MemoryBytes:      s.MemoryBytes,
		MemoryLimitBytes: s.MemoryLimitBytes,
		NetRxBytes:       s.NetRxBytes,
		NetTxBytes:       s.NetTxBytes,
		PIDs:             s.PIDs,
		SampledAt:        formatTimeValue(s.SampledAt, loc),
	}
}

// RevisionResponse 是详情里的版本项。
type RevisionResponse struct {
	Revision     uint32  `json:"revision"`      // 版本号
	BuildID      string  `json:"build_id"`      // 构建 ID
	Status       string  `json:"status"`        // submitted / building / built / running / failed / superseded
	Image        string  `json:"image"`         // 镜像名
	ImagePresent bool    `json:"image_present"` // 镜像是否还在（false 表示不可回滚）
	SourceBytes  int64   `json:"source_bytes"`  // 源码字节数
	Error        string  `json:"error"`         // 失败原因
	BuiltAt      *string `json:"built_at"`      // 构建完成时刻
}

// NewRevisionResponse 转换版本项。
func NewRevisionResponse(v app.RevisionView, loc *time.Location) RevisionResponse {
	return RevisionResponse{
		Revision:     v.Build.Revision,
		BuildID:      v.Build.ID,
		Status:       v.Build.Status,
		Image:        v.Build.Image,
		ImagePresent: v.ImagePresent,
		SourceBytes:  v.Build.SourceBytes,
		Error:        v.Build.Error,
		BuiltAt:      formatTime(v.Build.FinishedAt, loc),
	}
}

// AppDetailResponse 是 GET /v1/apps/:id 的响应。
type AppDetailResponse struct {
	App       AppResponse        `json:"app"`       // 库字段
	Container *ContainerView     `json:"container"` // 容器实况，可能为 null
	Stats     *StatsView         `json:"stats"`     // 资源采样，可能为 null
	Revisions []RevisionResponse `json:"revisions"` // 版本历史（最新在前）
}

// NewAppDetailResponse 组装详情响应。
func NewAppDetailResponse(d *app.Detail, loc *time.Location) AppDetailResponse {
	out := AppDetailResponse{
		App:       NewAppResponse(d.App, loc),
		Container: NewContainerView(d.Container, portOf(d.App), loc),
		Stats:     NewStatsView(d.Stats, loc),
		Revisions: make([]RevisionResponse, 0, len(d.Revisions)),
	}
	for _, v := range d.Revisions {
		out.Revisions = append(out.Revisions, NewRevisionResponse(v, loc))
	}
	return out
}

// AppListItem 是列表项。
type AppListItem struct {
	AppResponse
	Container *ContainerView `json:"container"` // 容器实况，可能为 null
}

// AppListResponse 是 GET /v1/apps 的响应。
type AppListResponse struct {
	Owner uint64        `json:"owner"` // 查询的 owner
	Total int64         `json:"total"` // 命中总数（分页前）
	Items []AppListItem `json:"items"` // 当前页
}

// NewAppListResponse 组装列表响应。
func NewAppListResponse(owner uint64, items []app.Item, total int64, loc *time.Location) AppListResponse {
	out := AppListResponse{Owner: owner, Total: total, Items: make([]AppListItem, 0, len(items))}
	for i := range items {
		it := items[i]
		out.Items = append(out.Items, AppListItem{
			AppResponse: NewAppResponse(it.App, loc),
			Container:   NewContainerView(it.Container, portOf(it.App), loc),
		})
	}
	return out
}

// LifecycleResponse 是 start/stop/restart/rollback 的响应。
type LifecycleResponse struct {
	AppID            string         `json:"app_id"`            // 应用 ID
	Status           string         `json:"status"`            // 操作后的状态
	Revision         uint32         `json:"revision"`          // 操作后的版本号
	PreviousRevision uint32         `json:"previous_revision"` // 回滚前的版本号（仅 rollback）
	Image            string         `json:"image"`             // 使用的镜像
	Container        *ContainerView `json:"container"`         // 容器实况
	StartupMS        int64          `json:"startup_ms"`        // 启动耗时
	Restart          bool           `json:"restart"`           // 是否来自 restart
	Rollback         bool           `json:"rollback"`          // 是否来自 rollback
	StoppedAt        *string        `json:"stopped_at"`        // 停止时刻（仅 stop）
}

// NewLifecycleResponse 组装生命周期响应。
func NewLifecycleResponse(r *app.LifecycleResult, loc *time.Location) LifecycleResponse {
	out := LifecycleResponse{
		StartupMS: r.StartupMS,
		Restart:   r.Restart,
		Rollback:  r.Rollback,
	}
	if r.App != nil {
		out.AppID = r.App.ID
		out.Status = r.App.Status
		out.Revision = r.App.Revision
		out.Image = r.App.Image
		out.Container = NewContainerView(r.Container, r.App.Port, loc)
	}
	out.PreviousRevision = r.PreviousRev
	return out
}

// DeleteResponse 是 DELETE /v1/apps/:id 的响应。
type DeleteResponse struct {
	ID      string         `json:"id"`      // 被删除的应用 ID
	Deleted bool           `json:"deleted"` // 固定 true（重复删除返回 404）
	Removed map[string]int `json:"removed"` // 各类资源删除数量
}

// portOf 安全取端口（app 可能为 nil）。
func portOf(a *app.App) int {
	if a == nil {
		return 0
	}
	return a.Port
}

// kindOfImage 从镜像名推断版本（仅排障用，未对外暴露）。
func kindOfImage(b build.Build) string { return b.Image }
