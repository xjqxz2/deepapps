package apis

import (
	"log/slog"

	"github.com/gin-gonic/gin"

	"deepapps/apis/middleware"
	"deepapps/apis/v1"
)

// NewRouter 装配全部路由。
//
// 路由结构：
//
//	/healthz              无鉴权（容器健康检查 / 部署脚本）
//	/v1/reconcile         需要密钥，不需要 owner
//	/v1/apps*             需要密钥 + owner
//
// 注意：所有 /v1 接口都必须带 X-Deepapps-Key；owner 只对 apps 分组强制，
// 因为对账是全局操作，不属于某个用户。
func NewRouter(h *v1.Handler, apiKey string, logger *slog.Logger) *gin.Engine {
	if logger == nil {
		logger = slog.Default()
	}
	// 生产不需要 gin 的调试输出，但保留 Recovery 的语义（我们自己实现，能记堆栈）。
	gin.SetMode(gin.ReleaseMode)

	r := gin.New()
	r.Use(
		middleware.RequestID(),
		middleware.Recovery(logger),
		middleware.AccessLog(logger),
	)

	r.GET("/healthz", h.Health)

	api := r.Group("/v1", middleware.Auth(apiKey))
	api.POST("/reconcile", h.Reconcile)

	apps := api.Group("/apps", middleware.Owner())
	{
		apps.POST("", h.Create)                  // 创建应用
		apps.GET("", h.List)                     // 列表（含真实容器状态）
		apps.GET("/:id", h.Detail)               // 详情
		apps.DELETE("/:id", h.Delete)            // 删除（容器+卷+镜像+源码）
		apps.PUT("/:id/source", h.UploadSource)  // 上传源码 tar
		apps.POST("/:id/build", h.Build)         // 触发构建（异步部署）
		apps.GET("/:id/builds/:bid", h.GetBuild) // 查询构建结果
		apps.POST("/:id/start", h.Start)         // 启动
		apps.POST("/:id/stop", h.Stop)           // 停止（保留容器）
		apps.POST("/:id/restart", h.Restart)     // 重启
		apps.POST("/:id/rollback", h.Rollback)   // 回滚到历史镜像
		apps.GET("/:id/logs", h.Logs)            // 容器日志尾部
	}

	return r
}
