// Package bootstrap 是组合根：装配依赖、按顺序启动、逆序优雅关闭。
//
// 启动顺序即依赖顺序：配置 → 日志 → 数据库 → Docker → 事件投递 → 构建 worker →
// 对账 → 回收 → HTTP。关闭顺序完全相反：HTTP 先停（不再进新请求），
// 再停后台任务，最后关数据库与 Docker 客户端。
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"deepapps/internal/app"
	"deepapps/internal/build"
	"deepapps/internal/config"
	"deepapps/internal/docker"
	"deepapps/internal/event"
	"deepapps/internal/reconcile"
	"deepapps/internal/recycle"

	"gorm.io/gorm"
)

// Boost 持有全部长生命周期对象，并负责它们的启停顺序。
type Boost struct {
	version string // 版本号（-ldflags 注入）

	logger *slog.Logger   // 日志
	cfg    *config.Config // 配置
	db     *gorm.DB       // 数据库
	engine docker.API     // Docker 能力（生产实现，测试可换 Fake）

	events     *event.Service     // 事件 outbox
	dispatcher *event.Dispatcher  // 事件投递器
	builds     *build.Service     // 构建服务
	apps       *app.Service       // 应用服务
	recon      *reconcile.Service // 对账
	recycle    *recycle.Service   // 回收

	httpSrv    *http.Server // 命令面 HTTP
	mcpSrv     *http.Server // MCP HTTP 端点（供 deeptalk 调用）
	gatewaySrv *http.Server // 内网路径网关（供 nginx 转发 /apps/<app_id>）

	// 后台任务的取消与等待。
	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup
}

// New 创建启动器。
func New() *Boost {
	return &Boost{version: "dev"}
}

// WithVersion 注入构建信息（main 从 -ldflags 变量传入）。
func (b *Boost) WithVersion(version string) *Boost {
	b.version = version
	return b
}

// Run 按顺序启动各设备。任一步失败都会回滚已启动的部分。
func (b *Boost) Run() error {
	// 1) 配置
	cfg, err := loadConfig()
	if err != nil {
		return fmt.Errorf("加载配置: %w", err)
	}
	b.cfg = cfg

	// 2) 日志
	b.logger = newLogger(cfg)
	b.logger.Info("deepapps 启动中", "version", b.version, "env", cfg.App.Env,
		"addr", cfg.App.Addr, "data_dir", cfg.App.DataDir)

	// 3) 数据库
	db, err := openDatabase(b.logger, cfg)
	if err != nil {
		return fmt.Errorf("打开数据库: %w", err)
	}
	b.db = db

	// 4) Docker 客户端。daemon 暂时不可达不阻止启动：
	//    控制面要能起来报错、要能被对账自愈，而不是一起挂掉。
	engine, err := openEngine(b.logger, cfg)
	if err != nil {
		return fmt.Errorf("创建 Docker 客户端: %w", err)
	}
	b.engine = engine

	// 5) 业务装配
	b.events, b.dispatcher = newEventStack(cfg, db, b.logger)
	b.builds = build.NewService(db, cfg, engine, b.events, b.logger)
	b.apps = app.NewService(db, cfg, engine, b.builds, b.events, b.logger)
	// 构建成功后由 app 负责起容器：接口定义在 build，实现注入在这里，避免包循环。
	b.builds.SetOnBuilt(b.apps)
	b.recon = reconcile.NewService(cfg, b.apps, b.builds, engine, b.logger)
	b.recycle = recycle.NewService(cfg, b.apps, engine, b.logger)

	// 6) 后台任务
	b.bgCtx, b.bgCancel = context.WithCancel(context.Background())
	b.startBuildWorkers()
	b.startDispatcher()
	b.startReconcile()
	b.startRecycle()

	// 7) HTTP（最后启动：确保后台任务已就绪）
	if err := b.startHTTP(); err != nil {
		b.shutdown(context.Background())
		return fmt.Errorf("启动 HTTP: %w", err)
	}
	// 8) MCP 端点：它通过 HTTP 回调命令面，必须放在命令面之后启动。
	if err := b.startMCP(); err != nil {
		b.shutdown(context.Background())
		return fmt.Errorf("启动 MCP: %w", err)
	}
	// 9) 路径网关：把 /apps/<app_id> 转到对应应用容器（nginx 的前置路由）。
	if err := b.startGateway(); err != nil {
		b.shutdown(context.Background())
		return fmt.Errorf("启动网关: %w", err)
	}
	return nil
}

// Waiting 阻塞等待退出信号，然后按逆序关闭。
func (b *Boost) Waiting() {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	received := <-sig
	b.logger.Info("收到退出信号，开始优雅关闭", "signal", received.String())

	// 关闭总预算 20s：HTTP 最多 10s，后台任务最多 10s。
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	b.shutdown(ctx)
	b.logger.Info("已退出")
}

// shutdown 逆序关闭：HTTP → 后台任务 → Docker → 数据库。
func (b *Boost) shutdown(ctx context.Context) {
	// 先停对外入口（网关、MCP），它们的请求最终会打到命令面。
	b.stopGateway(ctx)
	b.stopMCP(ctx)

	// HTTP 先停，避免关闭过程中还有新请求进来动容器。
	if b.httpSrv != nil {
		stopCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		if err := b.httpSrv.Shutdown(stopCtx); err != nil {
			b.logger.Warn("HTTP 关闭超时", "err", err)
		}
		cancel()
	}

	// 后台任务：取消 ctx 后等它们自己收尾（构建会中断，对账/回收立即退出）。
	if b.bgCancel != nil {
		b.bgCancel()
	}
	done := make(chan struct{})
	go func() {
		b.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		b.logger.Warn("后台任务关闭超时")
	}

	if b.engine != nil {
		if err := b.engine.Close(); err != nil {
			b.logger.Warn("关闭 Docker 客户端失败", "err", err)
		}
	}

	if b.db != nil {
		if sqlDB, err := b.db.DB(); err == nil {
			if err := sqlDB.Close(); err != nil {
				b.logger.Warn("关闭数据库失败", "err", err)
			}
		}
	}
}

// startBackground 启动一个后台循环并登记到 WaitGroup。
func (b *Boost) startBackground(name string, run func(context.Context) error) {
	b.bgWG.Add(1)
	go func() {
		defer b.bgWG.Done()
		if err := run(b.bgCtx); err != nil && !errors.Is(err, context.Canceled) {
			b.logger.Error("后台任务退出", "task", name, "err", err)
		}
	}()
}
