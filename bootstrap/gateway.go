package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"net"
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
	apps *app.Service
}

// ResolveForGateway 实现 gateway.Resolver。
func (r gatewayResolver) ResolveForGateway(ctx context.Context, appID string) (gateway.Target, error) {
	target, err := r.apps.ResolveRunning(ctx, appID)
	switch {
	case errors.Is(err, app.ErrNotFound):
		return gateway.Target{}, gateway.ErrNotFound
	case errors.Is(err, app.ErrNotRunning):
		return gateway.Target{Status: target.Status}, gateway.ErrNotRunning
	case err != nil:
		return gateway.Target{}, err
	}
	return gateway.Target{IP: target.IP, Port: target.Port, Status: target.Status}, nil
}

// startGateway 启动内网路径网关（供 nginx 转发 /apps/<app_id>）。
func (b *Boost) startGateway() error {
	if !b.cfg.Gateway.Enabled {
		b.logger.Info("路径网关已禁用（gateway.enabled=false）")
		return nil
	}

	gw := gateway.New(gateway.Config{
		Resolver: gatewayResolver{apps: b.apps},
		Logger:   b.logger,
	})

	ln, err := net.Listen("tcp", b.cfg.Gateway.Listen)
	if err != nil {
		return fmt.Errorf("监听网关 %s: %w", b.cfg.Gateway.Listen, err)
	}

	srv := &http.Server{
		Handler: gw,
		// 用户浏览器直连（经 nginx），读写都要给足：应用可能返回大文件或流式输出。
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	b.gatewaySrv = srv

	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			b.logger.Error("路径网关退出", "err", err)
		}
	}()

	b.logger.Info("路径网关已监听", "addr", b.cfg.Gateway.Listen, "prefix", "/apps/")
	return nil
}

// stopGateway 关闭路径网关。
func (b *Boost) stopGateway(ctx context.Context) {
	if b.gatewaySrv == nil {
		return
	}
	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := b.gatewaySrv.Shutdown(stopCtx); err != nil {
		b.logger.Warn("网关关闭超时", "err", err)
	}
}
