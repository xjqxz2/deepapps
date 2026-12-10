package apis

import (
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"deepapps/apis/middleware"
	"deepapps/apis/v1"
)

// NewRouter 装配全部路由。
//
// 路由结构：
//
//	/healthz              无鉴权（容器健康检查 / 部署脚本）
//	/apps/<app_id>/…      无鉴权：用户应用的公网路径，由 nginx 反代进来
//	/v1/reconcile         需要密钥，不需要 owner
//	/v1/apps*             需要密钥 + owner
//
// /apps/ 与 /v1/ 共用同一个监听端口：对外只有 nginx 一个入口，
// 没必要为页面再开一个端口（多一个端口就多一处要盯的暴露面）。
//
// 注意：所有 /v1 接口都必须带 X-Deepapps-Key；owner 只对 apps 分组强制，
// 因为对账是全局操作，不属于某个用户。
func NewRouter(h *v1.Handler, apiKey string, logger *slog.Logger, appsHandler http.Handler) *gin.Engine {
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

	// 用户应用页面：nginx 把 /apps/<app_id>/ 反代到这里，由 deepapps 转发到容器。
	// 这条路由**不加鉴权**——它面向浏览器；访问控制靠「知道 app_id」。
	if appsHandler != nil {
		r.Any("/apps/*path", gin.WrapH(appsHandler))
	}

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
		apps.POST("/:id/invoke", h.Invoke)       // 在应用容器里执行一次 HTTP 调用
	}

	return r
}
