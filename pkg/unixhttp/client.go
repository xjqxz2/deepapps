// Package unixhttp 提供走 unix domain socket 的 HTTP 客户端。
//
// 事件回调必须走 unix socket 而不是 TCP：应用容器与 deepapps 同宿主，
// 走 TCP 就等于任何能访问该端口的进程都能伪造部署事件。
package unixhttp

import (
	"context"
	"net"
	"net/http"
	"time"
)

// NewClient 返回一个所有请求都拨号到指定 unix socket 的 http.Client。
//
// socketPath 形如 /run/dt/internal.sock；请求 URL 里的主机名会被忽略
// （http.Transport 的 DialContext 优先于 DNS 解析），所以调用方写 http://unix/... 即可。
func NewClient(socketPath string, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		// 回调用量很小，连接数保持极少即可，避免长期占着 fd。
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     30 * time.Second,
		DisableCompression:  true,
	}
	return &http.Client{Transport: transport, Timeout: timeout}
}
