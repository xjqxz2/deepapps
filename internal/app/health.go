package app

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"
)

// forceStopGrace 是「内部拆除旧容器」时的停止宽限。
//
// 与 runtime.stop_timeout（默认 10s，用于显式 POST /stop）区分开：
// 部署/回滚/重建路径上我们马上就要删掉容器，没必要等它优雅退出。
const forceStopGrace = 2 * time.Second

// 探活的超时常量：TCP 连接 1s、HTTP 整体 2s。
// 健康检查是同步流程的一部分，超时太长会把 start 接口拖成分钟级。
const (
	dialTimeout  = 1 * time.Second
	probeTimeout = 2 * time.Second
)

// probeHTTP 做一次健康探测。
//
// 判定：TCP 能连上、HTTP 状态码 < 500 即视为健康。
// 404 是健康的——很多应用只在 /api 之类的路径注册路由，根路径 404 不代表挂了。
// 5xx 视为不健康：应用起来了但自身报错，这时候放流量进去只会把错误暴露给用户。
func probeHTTP(ctx context.Context, ip string, port int, path string) bool {
	addr := net.JoinHostPort(ip, fmt.Sprintf("%d", port))

	// 先探 TCP：连接被拒说明端口还没监听，直接短超时失败，比等 HTTP 超时快得多。
	dialer := net.Dialer{Timeout: dialTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = conn.Close()

	reqCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		return false
	}
	// 用独立的 client 且禁用长连接：探活频率低，没必要维护连接池，
	// 也避免探测用的连接长期占着容器侧的 accept 队列。
	client := &http.Client{
		Timeout: probeTimeout,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext:       (&net.Dialer{Timeout: dialTimeout}).DialContext,
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	// 只关心状态码，body 直接丢弃并关闭，防止连接泄漏。
	_ = resp.Body.Close()
	return resp.StatusCode < 500
}
