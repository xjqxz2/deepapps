package bootstrap

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"deepapps/internal/config"
	"deepapps/internal/mcp"
)

// startMCP 启动 MCP HTTP 端点（供 deeptalk 作为 MCP 客户端调用）。
//
// 与命令面分开监听：命令面 :9823 是普通 REST（deeptalk 后端代码用），
// MCP :9824 是工具接口（deeptalk 里的 agent 用）。分开的好处是
// 两者可以独立开关、独立限流，也不会让 MCP 的长连接拖慢命令面。
func (b *Boost) startMCP() error {
	if !b.cfg.MCP.Enabled {
		b.logger.Info("MCP 端点已禁用（mcp.enabled=false）")
		return nil
	}

	handler := mcp.NewHTTPHandler(mcp.HTTPConfig{
		BaseURL: b.controlPlaneURL(),
		APIKey:  b.cfg.App.APIKey,
		Timeout: 180 * time.Second,
		Version: b.version,
		Logger:  b.logger,
	})

	for _, addr := range config.SplitAddrs(b.cfg.MCP.Listen) {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("监听 MCP %s: %w", addr, err)
		}

		srv := &http.Server{
			Handler: handler,
			// MCP 的 streamable HTTP 有长连接（SSE），读超时不能设太小；
			// 写超时不设：SSE 连接会一直挂着。
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
		b.mcpSrvs = append(b.mcpSrvs, srv)

		go func(srv *http.Server, ln net.Listener) {
			if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
				b.logger.Error("MCP 服务退出", "err", err)
			}
		}(srv, ln)

		b.logger.Info("MCP 端点已监听", "addr", addr, "path", "/mcp")
	}
	return nil
}

// stopMCP 关闭 MCP 端点。
func (b *Boost) stopMCP(ctx context.Context) {
	for _, srv := range b.mcpSrvs {
		stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := srv.Shutdown(stopCtx); err != nil {
			b.logger.Warn("MCP 关闭超时", "err", err)
		}
		cancel()
	}
}

// controlPlaneURL 推导「本进程命令面」的可访问地址。
//
// MCP 端点通过 HTTP 回调命令面（而不是直接调 internal），所以需要一个真实地址。
// 监听在 0.0.0.0 / :: 时不能拿它当目标，换成回环。
func (b *Boost) controlPlaneURL() string {
	addr := b.cfg.App.Addr
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://127.0.0.1:9823"
	}
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(strings.Trim(host, "[]"), port)
}
