package event

import (
	"time"
)

// 事件类型常量。
// 这八个类型是 deeptalk 侧的固定契约，新增类型必须先在 SPEC 里登记。
const (
	TypeBuildStarted   = "build.started"   // 开始构建
	TypeBuildSucceeded = "build.succeeded" // 构建成功（镜像已 tag）
	TypeBuildFailed    = "build.failed"    // 构建失败
	TypeAppStarted     = "app.started"     // 健康检查通过、已可反代
	TypeAppStopped     = "app.stopped"     // 主动停止 / 应用自行退出
	TypeAppRecycled    = "app.recycled"    // TTL 或闲置回收
	TypeAppCrashed     = "app.crashed"     // 崩溃、启动失败、容器丢失
	TypeAppDeleted     = "app.deleted"     // 应用被删除
)

// 停止原因常量，放进 detail.reason，deeptalk 按它分支展示。
const (
	ReasonRequested          = "requested"              // 调用方主动 stop
	ReasonExitZero           = "exit_zero"              // 应用自己以 0 退出
	ReasonTTLExpired         = "ttl_expired"            // TTL 到期
	ReasonIdleTimeout        = "idle_timeout"           // 闲置超时
	ReasonCrashLoop          = "crash_loop"             // 崩溃循环
	ReasonHealthCheckFailed  = "health_check_failed"    // 启动后健康检查不通过
	ReasonContainerStartFail = "container_start_failed" // 容器起不来
	ReasonContainerGone      = "container_gone"         // 容器被外部删除
)

// ContainerRef 是事件里的容器引用。
// 只回容器名与端口，**不拼公网 URL**——那是 deeptalk 的事。
type ContainerRef struct {
	Name string `json:"name"` // 容器名，形如 app-<ulid>
	Port int    `json:"port"` // 容器内监听端口
}

// Envelope 是回调 body 的完整结构。
type Envelope struct {
	EventID   string        `json:"event_id"`  // evt_ + ULID，全局唯一，供 deeptalk 去重
	Seq       int64         `json:"seq"`       // 每 app 单调递增
	Type      string        `json:"type"`      // 见上方常量
	AppID     string        `json:"app_id"`    // 应用 ID
	Owner     uint64        `json:"owner"`     // 属主用户 ID
	Revision  uint32        `json:"revision"`  // 关联版本号
	At        string        `json:"at"`        // 产生时刻（RFC3339 + 配置时区）
	Container *ContainerRef `json:"container"` // 与容器无关的事件（build.*）为 null
	Detail    any           `json:"detail"`    // 按类型定义的详情
}

// BuildStartedDetail 是 build.started 的 detail。
type BuildStartedDetail struct {
	Revision uint32 `json:"revision"` // 版本号
	BuildID  string `json:"build_id"` // 构建 ID
}

// BuildSucceededDetail 是 build.succeeded 的 detail。
type BuildSucceededDetail struct {
	Revision       uint32 `json:"revision"`         // 版本号
	BuildID        string `json:"build_id"`         // 构建 ID
	DurationMS     int64  `json:"duration_ms"`      // 构建耗时（毫秒）
	Image          string `json:"image"`            // 镜像名
	ImageSizeBytes int64  `json:"image_size_bytes"` // 镜像大小（字节）
}

// BuildFailedDetail 是 build.failed 的 detail。
type BuildFailedDetail struct {
	Revision   uint32 `json:"revision"`    // 版本号
	BuildID    string `json:"build_id"`    // 构建 ID
	DurationMS int64  `json:"duration_ms"` // 构建耗时（毫秒）
	LogTail    string `json:"log_tail"`    // 日志尾部，截断到 4KB
	Reason     string `json:"reason"`      // 失败原因（人可读）
}

// AppStartedDetail 是 app.started 的 detail。
type AppStartedDetail struct {
	Revision  uint32 `json:"revision"`   // 版本号
	Health    string `json:"health"`     // 固定 "ok"
	StartupMS int64  `json:"startup_ms"` // 从 create 到首次健康的耗时
	Restart   bool   `json:"restart"`    // 是否来自 restart 接口
	Rollback  bool   `json:"rollback"`   // 是否来自 rollback 接口
}

// AppStoppedDetail 是 app.stopped 的 detail。
type AppStoppedDetail struct {
	Revision uint32 `json:"revision"`  // 版本号
	Reason   string `json:"reason"`    // requested / exit_zero
	ExitCode int    `json:"exit_code"` // 退出码
}

// AppRecycledDetail 是 app.recycled 的 detail。
type AppRecycledDetail struct {
	Revision      uint32 `json:"revision"`       // 版本号
	Reason        string `json:"reason"`         // ttl_expired / idle_timeout
	UptimeSeconds int64  `json:"uptime_seconds"` // 运行时长（秒）
}

// AppCrashedDetail 是 app.crashed 的 detail。
type AppCrashedDetail struct {
	Revision uint32 `json:"revision"`  // 版本号
	Reason   string `json:"reason"`    // crash_loop / health_check_failed / ...
	ExitCode int    `json:"exit_code"` // 退出码，未知为 0
	LogTail  string `json:"log_tail"`  // 日志尾部，截断到 4KB，可为空
}

// AppDeletedDetail 是 app.deleted 的 detail。
type AppDeletedDetail struct {
	Revision uint32 `json:"revision"` // 删除时的版本号
}

// TruncateTail 保留字符串的**尾部**，并保证不截断在 UTF-8 字符中间。
//
// 为什么保留尾部而不是头部：构建失败的原因几乎总在最后几行（依赖装不上、编译报错），
// 头部通常只是 "Step 1/5 : FROM ..."。
func TruncateTail(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := s[len(s)-maxBytes:]
	// 回退到最近的字符边界，避免出现半个汉字导致的非法 UTF-8。
	for i := 0; i < 4 && i < len(cut); i++ {
		if cut[i]&0xC0 != 0x80 {
			cut = cut[i:]
			break
		}
	}
	return cut
}

// FormatTime 按指定时区输出 RFC3339。
// 数据库一律存 UTC，只有出参（含事件）才转本地时区。
func FormatTime(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return t.UTC().In(loc).Format(time.RFC3339)
}
