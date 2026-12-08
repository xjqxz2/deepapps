package bootstrap

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"deepapps/internal/config"
	"deepapps/internal/docker"
)

// openEngine 创建 Docker 客户端并做一次连通性检查。
//
// 检查失败**不阻止启动**：控制面必须先活着，才能把「Docker 不可用」这个事实
// 通过 /healthz 与错误码告诉调用方；对账任务也会在 daemon 恢复后自动对齐。
func openEngine(log *slog.Logger, cfg *config.Config) (docker.API, error) {
	engine, err := docker.New(cfg.Docker.Host, cfg.Docker.NegotiateVersion)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := engine.Ping(ctx); err != nil {
		log.Warn("Docker daemon 暂不可达，服务继续启动（对账会自愈）",
			"host", cfg.Docker.Host, "err", err)
		return engine, nil
	}

	// 打印一次 daemon 侧信息，便于确认「我们连的到底是哪个 docker」。
	if v, verr := enginePingVersion(ctx, engine); verr == nil {
		log.Info("Docker 已连接", "host", cfg.Docker.Host, "server", v)
	} else {
		log.Info("Docker 已连接", "host", cfg.Docker.Host)
	}
	return engine, nil
}

// enginePingVersion 取 daemon 版本（尽力而为，失败不算错误）。
func enginePingVersion(ctx context.Context, e docker.API) (string, error) {
	type versioner interface {
		ServerVersion(ctx context.Context) (string, error)
	}
	if v, ok := e.(versioner); ok {
		return v.ServerVersion(ctx)
	}
	return "", fmt.Errorf("不支持版本查询")
}
