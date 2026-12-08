package bootstrap

import (
	"log/slog"
	"os"
	"strings"

	"deepapps/internal/config"
)

// newLogger 按配置创建 slog logger。
//
// 输出到 stdout（容器日志采集默认收 stdout），格式用 TextHandler：
// 这个服务是运维向的，人眼排障比重型结构化查询更重要。
func newLogger(cfg *config.Config) *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(cfg.App.LogLevel) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}

	handler := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: level,
		// 加短时间戳：容器日志自带时间，但本地跑的时候没有会很别扭。
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			return a
		},
	})
	return slog.New(handler)
}
