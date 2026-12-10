package bootstrap

import (
	"context"
	"errors"
	"net/http"
	"time"

	"deepapps/internal/app"
	"deepapps/internal/gateway"
)

// gatewayResolver 把 app.Service 适配成网关的解析器。
//
// 适配放在组合根而不是让 app 依赖 gateway：业务包不该知道「有个 HTTP 网关」
// 这种事，它只回答「这个应用现在跑在哪」。
type gatewayResolver struct {
	apps          *app.Service
	coldStartWait time.Duration
}

// EnsureForGateway 实现 gateway.Resolver：需要时按需冷启动。
func (r gatewayResolver) EnsureForGateway(ctx context.Context, appID string) (gateway.Target, error) {
	target, err := r.apps.EnsureRunning(ctx, appID, r.coldStartWait)
	switch {
	case errors.Is(err, app.ErrNotFound):
		return gateway.Target{}, gateway.ErrNotFound
	case errors.Is(err, app.ErrColdStartTimeout):
		return gateway.Target{Status: target.Status}, gateway.ErrStarting
	case errors.Is(err, app.ErrNotRunning):
		return gateway.Target{Status: target.Status}, gateway.ErrNotRunning
	case err != nil:
		return gateway.Target{}, err
	}
	return gateway.Target{IP: target.IP, Port: target.Port, Status: target.Status}, nil
}

// newGatewayHandler 构造路径网关处理器。
//
// 它挂在主服务的 /apps/*path 上，不单独占端口：对外只有 nginx 一个入口，
// 页面与 API 共用一个端口，少一处暴露面也少一处要配的东西。
func (b *Boost) newGatewayHandler() http.Handler {
	if !b.cfg.Gateway.Enabled {
		b.logger.Info("路径网关已禁用（gateway.enabled=false）")
		return nil
	}
	wait := time.Duration(b.cfg.Gateway.ColdStartTimeoutSec) * time.Second
	if wait <= 0 {
		wait = 25 * time.Second
	}
	return gateway.New(gateway.Config{
		Resolver: gatewayResolver{apps: b.apps, coldStartWait: wait},
		// 页面被访问即视为使用：顺延 TTL（网关内部按 60 秒节流）。
		Touch: func(ctx context.Context, appID string) {
			if err := b.apps.Touch(ctx, appID); err != nil {
				b.logger.Warn("顺延应用生命周期失败", "app_id", appID, "err", err)
			}
		},
		Logger: b.logger,
	})
}
