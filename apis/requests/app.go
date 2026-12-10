// Package requests 定义各接口的入参，并自带 Bind 方法。
//
// 约定：控制器只调用 req.Bind(c) 做「格式校验」，业务规则（区间、白名单、状态机）
// 一律在 internal 层——这样同一套规则在 HTTP 之外（对账、回收）也能复用。
package requests

import (
	"github.com/gin-gonic/gin"
)

// CreateAppRequest 是 POST /v1/apps 的入参。
type CreateAppRequest struct {
	Name       string  `json:"name" binding:"required,min=1,max=48"` // 展示名
	Slug       string  `json:"slug" binding:"omitempty,max=32"`      // URL 片段，可选
	Kind       string  `json:"kind" binding:"required"`              // static / node / python / go
	BaseImage  string  `json:"base_image"`                           // 可选，白名单校验
	Port       int     `json:"port"`                                 // 容器内端口
	MemoryMB   int64   `json:"memory_mb"`                            // 内存上限（MB）
	CPU        float64 `json:"cpu"`                                  // CPU 上限（核）
	TTLSeconds int     `json:"ttl_seconds"`                          // TTL 秒数；-1 表示永不过期
}

// Bind 绑定 JSON body。
func (r *CreateAppRequest) Bind(c *gin.Context) error {
	return c.ShouldBindJSON(r)
}

// ListAppsRequest 是 GET /v1/apps 的查询参数。
type ListAppsRequest struct {
	Owner  uint64 `form:"owner"`                                   // 可选；传了就必须与 X-Deepapps-Owner 一致（防跨用户列举）
	Status string `form:"status"`                                  // 逗号分隔的状态过滤
	Limit  int    `form:"limit" binding:"omitempty,min=1,max=200"` // 每页条数，默认 50
	Offset int    `form:"offset" binding:"omitempty,min=0"`        // 偏移
}

// Bind 绑定 query。
func (r *ListAppsRequest) Bind(c *gin.Context) error {
	return c.ShouldBindQuery(r)
}

// AppIDRequest 是只带路径参数 :id 的请求。
type AppIDRequest struct {
	ID string `uri:"id" binding:"required"` // app_id，必须属于当前 owner
}

// Bind 绑定路径参数。
func (r *AppIDRequest) Bind(c *gin.Context) error {
	return c.ShouldBindUri(r)
}

// BuildRequest 是 POST /v1/apps/:id/build 的入参（可带 revision 做失败重试）。
type BuildRequest struct {
	Revision uint32 `json:"revision"` // 指定版本；0 表示取最新待构建版本
}

// Bind 绑定 JSON body；空 body 视为「不指定版本」，因此允许 EOF。
func (r *BuildRequest) Bind(c *gin.Context) error {
	if err := c.ShouldBindJSON(r); err != nil {
		// 空 body 是合法的（等价于 {}）。
		if err.Error() == "EOF" {
			return nil
		}
		// 只有 Content-Length 为 0 时才容忍，其它解析错误照常返回。
		if c.Request.ContentLength == 0 {
			return nil
		}
		return err
	}
	return nil
}

// BuildIDRequest 是 GET /v1/apps/:id/builds/:bid 的路径参数。
type BuildIDRequest struct {
	ID      string `uri:"id" binding:"required"`  // app_id
	BuildID string `uri:"bid" binding:"required"` // build_id
}

// Bind 绑定路径参数。
func (r *BuildIDRequest) Bind(c *gin.Context) error {
	return c.ShouldBindUri(r)
}

// RollbackRequest 是 POST /v1/apps/:id/rollback 的入参。
type RollbackRequest struct {
	Revision uint32 `json:"revision" binding:"required,min=1"` // 目标版本，必须已构建过
}

// Bind 绑定 JSON body。
func (r *RollbackRequest) Bind(c *gin.Context) error {
	return c.ShouldBindJSON(r)
}

// LogsRequest 是 GET /v1/apps/:id/logs 的查询参数。
type LogsRequest struct {
	Tail int `form:"tail" binding:"omitempty,min=1,max=2000"` // 行数，默认 200，上限 2000
}

// Bind 绑定 query。
func (r *LogsRequest) Bind(c *gin.Context) error {
	return c.ShouldBindQuery(r)
}

// InvokeAppRequest 是 POST /v1/apps/:id/invoke 的入参。
//
// 用途：让调用方（agent）在应用容器里执行一次 HTTP 调用，
// 把「AI 写出来的应用」当成一个可执行的能力，而不只是一个页面。
type InvokeAppRequest struct {
	Method    string            `json:"method"`     // GET/POST/PUT/PATCH/DELETE/HEAD，默认 GET
	Path      string            `json:"path"`       // 以 / 开头的相对路径
	Headers   map[string]string `json:"headers"`    // 可选附加请求头
	Body      string            `json:"body"`       // 可选请求体（≤256KB）
	TimeoutMS int               `json:"timeout_ms"` // 可选超时，默认 30s，上限 120s
}

// Bind 绑定 JSON body。
func (r *InvokeAppRequest) Bind(c *gin.Context) error {
	return c.ShouldBindJSON(r)
}
