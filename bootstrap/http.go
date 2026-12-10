package bootstrap

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"deepapps/apis"
	"deepapps/apis/v1"
	"deepapps/internal/config"
	"deepapps/internal/event"
	"deepapps/pkg/unixhttp"

	"gorm.io/gorm"
)

// newEventStack 装配事件 outbox 与投递器。
//
// 投递客户端走 unix socket（不 TCP）：应用容器与 deepapps 同宿主，
// 走 TCP 就等于任何能访问该端口的进程都能伪造部署事件。
func newEventStack(cfg *config.Config, db *gorm.DB, logger *slog.Logger) (*event.Service, *event.Dispatcher) {
	client := unixhttp.NewClient(cfg.Event.Socket, cfg.Event.Timeout)
	dispatcher := event.NewDispatcher(db, cfg, client, logger)
	service := event.NewService(db, cfg, dispatcher, logger)
	return service, dispatcher
}

// startBuildWorkers 启动构建调度循环。
func (b *Boost) startBuildWorkers() {
	b.startBackground("build-worker", b.builds.Run)
}

// startDispatcher 启动事件投递循环。
func (b *Boost) startDispatcher() {
	b.startBackground("event-dispatcher", b.dispatcher.Run)
}

// startReconcile 启动周期对账。
func (b *Boost) startReconcile() {
	b.startBackground("reconcile", b.recon.Run)
}

// startRecycle 启动回收扫描。
func (b *Boost) startRecycle() {
	b.startBackground("recycle", b.recycle.Run)
}

// startHTTP 启动命令面 HTTP 服务。
//
// 先 Listen 再 Serve：端口被占用时能立刻返回错误，而不是在 goroutine 里悄悄失败。
func (b *Boost) startHTTP() error {
	handler := v1.NewHandler(
		b.cfg,
		b.apps,
		b.builds,
		b.recon,
		b.engine,
		b.events,
		b.logger,
		b.version,
	)
	router := apis.NewRouter(handler, b.cfg.App.APIKey, b.logger, b.newGatewayHandler())

	// 支持多个监听地址（逗号分隔）：本机进程走 127.0.0.1，容器走 docker 网桥地址。
	for _, addr := range config.SplitAddrs(b.cfg.App.Addr) {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("监听 %s: %w", addr, err)
		}

		srv := &http.Server{
			Handler: router,
			// 只读接口没有长连接需求，读超时给小一点可以挡慢速攻击。
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       120 * time.Second, // 源码上传 40MB 需要时间
			WriteTimeout:      180 * time.Second, // reconcile 可能跑很久
			IdleTimeout:       60 * time.Second,
		}
		b.httpSrvs = append(b.httpSrvs, srv)

		go func(srv *http.Server, ln net.Listener) {
			if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
				b.logger.Error("HTTP 服务退出", "err", err)
			}
		}(srv, ln)

		b.logger.Info("命令面已监听", "addr", addr)
	}
	return nil
}
