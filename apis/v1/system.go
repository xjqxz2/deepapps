package v1

import (
	"context"
	"time"

	"github.com/gin-gonic/gin"

	"deepapps/apis/responses"
)

// Reconcile 处理 POST /v1/reconcile：立刻做一次全量对齐。
//
// 与周期任务共用单飞锁：已有对账在跑时返回 200 + errors 提示，而不是排队等待
// （调用方是排障用的，等到超时没有意义）。
func (h *Handler) Reconcile(c *gin.Context) {
	// 手动触发时给一个宽松但有限的上限，避免 daemon 卡死把连接挂住。
	ctx, cancel := context.WithTimeout(c.Request.Context(), 180*time.Second)
	defer cancel()

	res, err := h.recon.Once(ctx)
	if err != nil {
		fail(c, h.logger, err)
		return
	}
	responses.OK(c, responses.NewReconcileResponse(res))
}

// Health 处理 GET /healthz：无鉴权，供容器健康检查与部署脚本使用。
//
// 返回 200 表示进程活着且 Docker 可达；Docker 不可达时返回 degraded + 503，
// 这样部署脚本的回滚逻辑能被触发，而不是「进程在但什么都干不了」。
func (h *Handler) Health(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()

	out := responses.HealthResponse{Version: h.version, Status: "ok", Docker: "ok"}

	if err := h.engine.Ping(ctx); err != nil {
		out.Docker = "down"
		out.Status = "degraded"
		h.logger.Warn("健康检查：Docker 不可达", "err", err)
	}

	out.Builds = h.builds.PendingCount()
	if h.events != nil {
		if n, err := h.events.Undelivered(ctx); err == nil {
			out.Undelivered = n
		}
	}

	if out.Status != "ok" {
		c.JSON(503, out)
		return
	}
	responses.OK(c, out)
}
