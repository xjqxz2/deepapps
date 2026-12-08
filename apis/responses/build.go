package responses

import (
	"time"

	"deepapps/internal/build"
	"deepapps/internal/reconcile"
)

// BuildResponse 是 GET /v1/apps/:id/builds/:bid 的响应。
type BuildResponse struct {
	ID          string  `json:"id"`           // bld_ + ULID
	AppID       string  `json:"app_id"`       // 所属应用
	Revision    uint32  `json:"revision"`     // 版本号
	Status      string  `json:"status"`       // 见版本状态机
	Image       string  `json:"image"`        // 镜像名，失败为空
	SourceBytes int64   `json:"source_bytes"` // 源码字节数
	LogTail     string  `json:"log_tail"`     // 构建日志尾部（库内 ≤16KB）
	Error       string  `json:"error"`        // 失败原因
	StartedAt   *string `json:"started_at"`   // 开始时刻（排队期间为 null）
	FinishedAt  *string `json:"finished_at"`  // 结束时刻
	DurationMS  int64   `json:"duration_ms"`  // 构建耗时
	CreatedAt   string  `json:"created_at"`   // 上传源码时刻
	UpdatedAt   string  `json:"updated_at"`   // 更新时间
}

// NewBuildResponse 转换构建记录。
func NewBuildResponse(b *build.Build, loc *time.Location) BuildResponse {
	if b == nil {
		return BuildResponse{}
	}
	var duration int64
	if b.StartedAt != nil && b.FinishedAt != nil {
		duration = b.FinishedAt.Sub(*b.StartedAt).Milliseconds()
	}
	return BuildResponse{
		ID:          b.ID,
		AppID:       b.AppID,
		Revision:    b.Revision,
		Status:      b.Status,
		Image:       b.Image,
		SourceBytes: b.SourceBytes,
		LogTail:     b.LogTail,
		Error:       b.Error,
		StartedAt:   formatTime(b.StartedAt, loc),
		FinishedAt:  formatTime(b.FinishedAt, loc),
		DurationMS:  duration,
		CreatedAt:   formatTimeValue(b.CreatedAt, loc),
		UpdatedAt:   formatTimeValue(b.UpdatedAt, loc),
	}
}

// TriggerBuildResponse 是 POST /v1/apps/:id/build 的响应。
type TriggerBuildResponse struct {
	BuildID  string `json:"build_id"` // 构建 ID，用于轮询结果
	AppID    string `json:"app_id"`   // 应用 ID
	Revision uint32 `json:"revision"` // 被构建的版本
	Status   string `json:"status"`   // submitted（排队）/ building（已开始）
	Queued   bool   `json:"queued"`   // 是否仍在队列里
}

// LogResponse 是 GET /v1/apps/:id/logs 的响应。
type LogResponse struct {
	AppID       string `json:"app_id"`       // 应用 ID
	Container   string `json:"container"`    // 容器名
	Tail        int    `json:"tail"`         // 请求的行数（已按上下限截断）
	Log         string `json:"log"`          // 文本日志
	Bytes       int    `json:"bytes"`        // 日志字节数
	Truncated   bool   `json:"truncated"`    // 是否因体积上限被截断
	CollectedAt string `json:"collected_at"` // 采集时刻
}

// SourceResponse 是 PUT /v1/apps/:id/source 的响应。
type SourceResponse struct {
	AppID       string `json:"app_id"`       // 应用 ID
	Revision    uint32 `json:"revision"`     // 新分配的版本号
	SourceBytes int64  `json:"source_bytes"` // 写入字节数
	FileCount   int    `json:"file_count"`   // 写入文件数
	Status      string `json:"status"`       // 固定 submitted
}

// ReconcileResponse 是 POST /v1/reconcile 的响应。
type ReconcileResponse struct {
	Adopted         int      `json:"adopted"`          // 收养数
	Updated         int      `json:"updated"`          // 状态修正数
	Missing         int      `json:"missing"`          // 容器丢失数
	Crashed         int      `json:"crashed"`          // 崩溃循环数
	Recycled        int      `json:"recycled"`         // 本轮回收数（由回收任务单独统计，这里恒为 0）
	Interrupted     int      `json:"interrupted"`      // 中断态收敛数
	NetworksCreated int      `json:"networks_created"` // 新建网络数
	NetworksRemoved int      `json:"networks_removed"` // 清理网络数
	DurationMS      int64    `json:"duration_ms"`      // 耗时
	Errors          []string `json:"errors"`           // 非致命错误
}

// NewReconcileResponse 转换对账结果。
func NewReconcileResponse(r *reconcile.Result) ReconcileResponse {
	if r == nil {
		return ReconcileResponse{Errors: []string{}}
	}
	errs := r.Errors
	if errs == nil {
		errs = []string{}
	}
	return ReconcileResponse{
		Adopted:         r.Adopted,
		Updated:         r.Updated,
		Missing:         r.Missing,
		Crashed:         r.Crashed,
		Recycled:        r.Recycled,
		Interrupted:     r.Interrupted,
		NetworksCreated: r.NetworksCreated,
		NetworksRemoved: r.NetworksRemoved,
		DurationMS:      r.DurationMS,
		Errors:          errs,
	}
}

// HealthResponse 是 /healthz 的响应（无鉴权，供容器健康检查用）。
type HealthResponse struct {
	Status      string `json:"status"`      // ok / degraded
	Docker      string `json:"docker"`      // ok / down
	Builds      int    `json:"builds"`      // 排队 + 执行中的构建数
	Undelivered int64  `json:"undelivered"` // 未投递事件数
	Version     string `json:"version"`     // 版本号（构建时注入）
}
