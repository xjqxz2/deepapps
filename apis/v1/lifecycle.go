package v1

import (
	"time"

	"github.com/gin-gonic/gin"

	"deepapps/apis/middleware"
	"deepapps/apis/requests"
	"deepapps/apis/responses"
)

// Start 处理 POST /v1/apps/:id/start。
func (h *Handler) Start(c *gin.Context) {
	owner := middleware.OwnerFrom(c)

	var req requests.AppIDRequest
	if err := req.Bind(c); err != nil {
		bindErr(c)
		return
	}

	res, err := h.apps.Start(c.Request.Context(), owner, req.ID)
	if err != nil {
		fail(c, h.logger, err)
		return
	}
	responses.OK(c, responses.NewLifecycleResponse(res, h.cfg.Location()))
}

// Stop 处理 POST /v1/apps/:id/stop：只停容器，保留容器（日志可查）。
func (h *Handler) Stop(c *gin.Context) {
	owner := middleware.OwnerFrom(c)

	var req requests.AppIDRequest
	if err := req.Bind(c); err != nil {
		bindErr(c)
		return
	}

	res, err := h.apps.Stop(c.Request.Context(), owner, req.ID)
	if err != nil {
		fail(c, h.logger, err)
		return
	}
	out := responses.NewLifecycleResponse(res, h.cfg.Location())
	now := time.Now().UTC().In(h.cfg.Location()).Format(time.RFC3339)
	out.StoppedAt = &now
	responses.OK(c, out)
}

// Restart 处理 POST /v1/apps/:id/restart：重启容器，不重新构建。
func (h *Handler) Restart(c *gin.Context) {
	owner := middleware.OwnerFrom(c)

	var req requests.AppIDRequest
	if err := req.Bind(c); err != nil {
		bindErr(c)
		return
	}

	res, err := h.apps.Restart(c.Request.Context(), owner, req.ID)
	if err != nil {
		fail(c, h.logger, err)
		return
	}
	responses.OK(c, responses.NewLifecycleResponse(res, h.cfg.Location()))
}

// Rollback 处理 POST /v1/apps/:id/rollback：用历史镜像秒级切回。
func (h *Handler) Rollback(c *gin.Context) {
	owner := middleware.OwnerFrom(c)

	var idReq requests.AppIDRequest
	if err := idReq.Bind(c); err != nil {
		bindErr(c)
		return
	}
	var req requests.RollbackRequest
	if err := req.Bind(c); err != nil {
		bindErr(c)
		return
	}

	res, err := h.apps.Rollback(c.Request.Context(), owner, idReq.ID, req.Revision)
	if err != nil {
		fail(c, h.logger, err)
		return
	}
	responses.OK(c, responses.NewLifecycleResponse(res, h.cfg.Location()))
}

// Logs 处理 GET /v1/apps/:id/logs：读容器 stdout + stderr 尾部。
func (h *Handler) Logs(c *gin.Context) {
	owner := middleware.OwnerFrom(c)

	var idReq requests.AppIDRequest
	if err := idReq.Bind(c); err != nil {
		bindErr(c)
		return
	}
	var req requests.LogsRequest
	if err := req.Bind(c); err != nil {
		bindErr(c)
		return
	}

	tail := req.Tail
	if tail <= 0 {
		tail = 200
	}
	if tail > 2000 {
		tail = 2000
	}

	res, container, err := h.apps.Logs(c.Request.Context(), owner, idReq.ID, tail)
	if err != nil {
		fail(c, h.logger, err)
		return
	}

	responses.OK(c, responses.LogResponse{
		AppID:       idReq.ID,
		Container:   container,
		Tail:        tail,
		Log:         res.Log,
		Bytes:       res.Bytes,
		Truncated:   res.Truncated,
		CollectedAt: time.Now().UTC().In(h.cfg.Location()).Format(time.RFC3339),
	})
}
