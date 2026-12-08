// Package v1 是命令面（deeptalk → deepapps）的控制器层。
//
// 职责边界：只做参数绑定、格式校验、调用 internal、写响应。
// 状态机、白名单、配额、Docker 调用全部在 internal；这里出现业务判断就是分层错了。
package v1

import (
	"log/slog"

	"deepapps/internal/app"
	"deepapps/internal/build"
	"deepapps/internal/config"
	"deepapps/internal/docker"
	"deepapps/internal/event"
	"deepapps/internal/reconcile"
)

// Handler 汇总所有控制器依赖。
// 用一个结构体承载这些方法，避免每个控制器各自持有同一批服务的副本。
type Handler struct {
	cfg     *config.Config     // 配置（时区、上限）
	apps    *app.Service       // 应用业务
	builds  *build.Service     // 构建业务
	recon   *reconcile.Service // 对账
	engine  docker.API         // Docker 能力（健康检查用）
	events  *event.Service     // 事件（健康检查用）
	logger  *slog.Logger       // 日志
	version string             // 版本号，构建时注入
}

// NewHandler 创建控制器集合。
func NewHandler(
	cfg *config.Config,
	apps *app.Service,
	builds *build.Service,
	recon *reconcile.Service,
	engine docker.API,
	events *event.Service,
	logger *slog.Logger,
	version string,
) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{
		cfg:     cfg,
		apps:    apps,
		builds:  builds,
		recon:   recon,
		engine:  engine,
		events:  events,
		logger:  logger,
		version: version,
	}
}

// loc 返回出参使用的时区。
func (h *Handler) loc() *timeLocation {
	return h.cfg.Location()
}
