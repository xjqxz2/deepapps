package v1

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"deepapps/apis/middleware"
	"deepapps/apis/requests"
	"deepapps/apis/responses"
)

// UploadSource 处理 PUT /v1/apps/:id/source：body 是 tar 流，落盘为一个新版本。
//
// 收流限额用 http.MaxBytesReader 一层兜住（配置 40MB），
// 解包阶段还有一次体量校验——两层都必要：前者防止把 40MB 以上的流读进内存，
// 后者防止 tar 头里声明的大小与实际内容不符。
func (h *Handler) UploadSource(c *gin.Context) {
	owner := middleware.OwnerFrom(c)
	ctx := c.Request.Context()

	var req requests.AppIDRequest
	if err := req.Bind(c); err != nil {
		bindErr(c)
		return
	}

	limit := h.cfg.Build.SourceMaxBytes
	body := http.MaxBytesReader(c.Writer, c.Request.Body, limit)

	res, err := h.apps.SaveSource(ctx, owner, req.ID, body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			responses.Fail(c, responses.CodeSourceTooLarge, "源码超过上限")
			return
		}
		fail(c, h.logger, err)
		return
	}

	responses.OK(c, responses.SourceResponse{
		AppID:       req.ID,
		Revision:    res.Revision,
		SourceBytes: res.SourceBytes,
		FileCount:   res.FileCount,
		Status:      "submitted",
	})
}

// Build 处理 POST /v1/apps/:id/build：入队并立即返回 build_id（异步部署）。
func (h *Handler) Build(c *gin.Context) {
	owner := middleware.OwnerFrom(c)

	var idReq requests.AppIDRequest
	if err := idReq.Bind(c); err != nil {
		bindErr(c)
		return
	}

	var req requests.BuildRequest
	if err := req.Bind(c); err != nil {
		bindErr(c)
		return
	}

	b, err := h.apps.TriggerBuild(c.Request.Context(), owner, idReq.ID, req.Revision)
	if err != nil {
		fail(c, h.logger, err)
		return
	}

	queued := b.Status != "building"
	responses.Accepted(c, responses.TriggerBuildResponse{
		BuildID:  b.ID,
		AppID:    b.AppID,
		Revision: b.Revision,
		Status:   b.Status,
		Queued:   queued,
	})
}

// GetBuild 处理 GET /v1/apps/:id/builds/:bid：查构建状态与日志尾部。
func (h *Handler) GetBuild(c *gin.Context) {
	var req requests.BuildIDRequest
	if err := req.Bind(c); err != nil {
		bindErr(c)
		return
	}

	// 先按 owner 校验应用归属，避免通过 build_id 探测别人的构建。
	if _, err := h.apps.Detail(c.Request.Context(), middleware.OwnerFrom(c), req.ID); err != nil {
		fail(c, h.logger, err)
		return
	}

	b, err := h.builds.Get(c.Request.Context(), req.ID, req.BuildID)
	if err != nil {
		fail(c, h.logger, err)
		return
	}
	responses.OK(c, responses.NewBuildResponse(b, h.cfg.Location()))
}
