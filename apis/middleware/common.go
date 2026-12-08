package middleware

import (
	"log/slog"
	"runtime"
	"time"

	"github.com/gin-gonic/gin"

	"deepapps/apis/responses"
	"deepapps/internal/model"
)

// ctxRequestIDKey 是 request id 在上下文里的键。
const ctxRequestIDKey = "deepapps.request_id"

// RequestID 透传或生成请求 ID，便于把日志与调用方记录对上。
func RequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader("X-Request-Id")
		if id == "" {
			id = model.ULIDSuffix(model.NewEventID())
		}
		c.Set(ctxRequestIDKey, id)
		c.Header("X-Request-Id", id)
		c.Next()
	}
}

// RequestIDFrom 取请求 ID。
func RequestIDFrom(c *gin.Context) string {
	v, ok := c.Get(ctxRequestIDKey)
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}

// Recovery 兜底 panic：返回统一错误码而不是让进程退出。
//
// 特权进程（持有 docker.sock）因为一个越界下标崩掉，等于所有应用一起宕，
// 所以这里必须兜住并记完整堆栈。
func Recovery(logger *slog.Logger) gin.HandlerFunc {
	if logger == nil {
		logger = slog.Default()
	}
	return func(c *gin.Context) {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("处理请求时 panic",
					"request_id", RequestIDFrom(c),
					"path", c.FullPath(),
					"method", c.Request.Method,
					"panic", r,
					"stack", stackTrace())
				responses.Fail(c, responses.CodeInternal, "服务内部错误")
			}
		}()
		c.Next()
	}
}

// AccessLog 打印访问日志。
//
// 只记录方法、路径、状态、耗时与 owner，**不记录 body、不记录密钥**：
// 密钥一旦进日志就等于泄漏，源码与容器日志体积也可能很大。
func AccessLog(logger *slog.Logger) gin.HandlerFunc {
	if logger == nil {
		logger = slog.Default()
	}
	return func(c *gin.Context) {
		begin := time.Now()
		c.Next()

		status := c.Writer.Status()
		level := slog.LevelInfo
		if status >= 500 {
			level = slog.LevelError
		} else if status >= 400 {
			level = slog.LevelWarn
		}

		// 4xx 是调用方问题，记 warn 便于发现 deeptalk 侧的调用错误。
		logger.Log(c.Request.Context(), level, "access",
			"request_id", RequestIDFrom(c),
			"method", c.Request.Method,
			"path", c.Request.URL.Path,
			"status", status,
			"ms", time.Since(begin).Milliseconds(),
			"owner", c.GetHeader("X-Deepapps-Owner"),
		)
	}
}

// stackTrace 取当前 goroutine 的堆栈字符串。
// 用 runtime.Stack 而不是 debug.Stack：前者可以复用缓冲，避免 panic 时再分配大对象。
func stackTrace() string {
	buf := make([]byte, 8192)
	n := runtime.Stack(buf, false)
	return string(buf[:n])
}
