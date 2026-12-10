package v1

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"deepapps/apis/middleware"
	"deepapps/apis/requests"
	"deepapps/apis/responses"
	"deepapps/internal/app"
)

// timeLocation 是 *time.Location 的别名，避免在控制器里反复 import time 只为了类型。
type timeLocation = time.Location

// Create 处理 POST /v1/apps：登记应用（只写库）。
func (h *Handler) Create(c *gin.Context) {
	owner := middleware.OwnerFrom(c)

	var req requests.CreateAppRequest
	if err := req.Bind(c); err != nil {
		bindErr(c)
		return
	}

	a, err := h.apps.Create(c.Request.Context(), owner, app.CreateRequest{
		Name:       req.Name,
		Slug:       req.Slug,
		Kind:       req.Kind,
		BaseImage:  req.BaseImage,
		Port:       req.Port,
		MemoryMB:   req.MemoryMB,
		CPU:        req.CPU,
		TTLSeconds: req.TTLSeconds,
	})
	if err != nil {
		fail(c, h.logger, err)
		return
	}
	responses.Created(c, responses.NewAppResponse(a, h.cfg.Location()))
}

// List 处理 GET /v1/apps：列出应用并附带真实容器状态。
func (h *Handler) List(c *gin.Context) {
	owner := middleware.OwnerFrom(c)

	var req requests.ListAppsRequest
	if err := req.Bind(c); err != nil {
		bindErr(c)
		return
	}
	// owner 传了就必须与请求头一致：否则等于允许跨用户列举。
	// 不传是正常用法（owner 由请求头决定），传了还传错才是问题。
	if req.Owner != 0 && req.Owner != owner {
		responses.Fail(c, responses.CodeInvalidArgument, "owner 参数与 X-Deepapps-Owner 不一致")
		return
	}

	limit := req.Limit
	if limit <= 0 {
		limit = 50
	}
	var statuses []string
	if s := strings.TrimSpace(req.Status); s != "" {
		for _, part := range strings.Split(s, ",") {
			if p := strings.TrimSpace(part); p != "" {
				statuses = append(statuses, p)
			}
		}
	}

	items, total, err := h.apps.List(c.Request.Context(), owner, statuses, limit, req.Offset)
	if err != nil {
		fail(c, h.logger, err)
		return
	}
	responses.OK(c, responses.NewAppListResponse(owner, items, total, h.cfg.Location()))
}

// Detail 处理 GET /v1/apps/:id：库字段 + 容器实况 + 资源占用 + 版本历史。
func (h *Handler) Detail(c *gin.Context) {
	owner := middleware.OwnerFrom(c)

	var req requests.AppIDRequest
	if err := req.Bind(c); err != nil {
		bindErr(c)
		return
	}

	d, err := h.apps.Detail(c.Request.Context(), owner, req.ID)
	if err != nil {
		fail(c, h.logger, err)
		return
	}
	responses.OK(c, responses.NewAppDetailResponse(d, h.cfg.Location()))
}

// Delete 处理 DELETE /v1/apps/:id：删容器 + 卷 + 镜像 + 源码 + 库记录。
func (h *Handler) Delete(c *gin.Context) {
	owner := middleware.OwnerFrom(c)

	var req requests.AppIDRequest
	if err := req.Bind(c); err != nil {
		bindErr(c)
		return
	}

	removed, err := h.apps.Delete(c.Request.Context(), owner, req.ID)
	if err != nil {
		fail(c, h.logger, err)
		return
	}
	responses.OK(c, responses.DeleteResponse{ID: req.ID, Deleted: true, Removed: removed})
}

// 确保 net/http 被引用（MaxBytesReader 在 build.go 里用）。
var _ = http.StatusOK

// Invoke 在应用容器里执行一次 HTTP 调用。
//
// 这是「应用通道」：agent 可以把 AI 写出来的应用当成工具调用（传参、拿返回值），
// 而不只是给用户一个页面链接。
func (h *Handler) Invoke(c *gin.Context) {
	owner := middleware.OwnerFrom(c)

	var idReq requests.AppIDRequest
	if err := idReq.Bind(c); err != nil {
		bindErr(c)
		return
	}
	var body requests.InvokeAppRequest
	if err := body.Bind(c); err != nil {
		bindErr(c)
		return
	}

	res, err := h.apps.Invoke(c.Request.Context(), owner, idReq.ID, app.InvokeRequest{
		Method:    body.Method,
		Path:      body.Path,
		Headers:   body.Headers,
		Body:      body.Body,
		TimeoutMS: body.TimeoutMS,
	})
	if err != nil {
		fail(c, h.logger, err)
		return
	}
	responses.OK(c, res)
}
