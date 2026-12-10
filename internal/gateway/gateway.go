// Package gateway 实现「按应用 ID 路由」的内网网关。
//
// 为什么需要它：应用容器跑在每用户网络 dt-u<uid> 里、**不发布宿主端口**，
// IP 由 Docker 分配且每次重建都会变。宿主上的 nginx 既不在那些网络里，
// 也不可能跟上这种变化（每次变化都改配置 + reload 是不可接受的）。
//
// 所以由 deepapps 提供这一段内部路由：它本来就持有 docker 客户端、
// 知道每个应用的容器 IP 与端口，也能直连那些网络。
//
// 边界：网关不监听独立端口，挂在主服务的 /apps/*path 上、**不负责公网入口**——
// TLS、域名、限流都在 nginx；网关只回答「这个 app_id 现在应该转到哪个 IP:端口」。
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"
)

// ErrNotFound 表示应用不存在。
var ErrNotFound = errors.New("应用不存在")

// ErrNotRunning 表示应用存在但当前没有可用的运行实例。
var ErrNotRunning = errors.New("应用未运行")

// ErrStarting 表示应用正在冷启动，等待超时。
var ErrStarting = errors.New("应用正在启动")

// Target 是网关解析出的后端地址。
type Target struct {
	IP     string // 容器在 dt-u<uid> 网络里的 IPv4
	Port   int    // 容器内监听端口
	Status string // 应用状态，用于错误提示
}

// Resolver 由 app.Service 实现：按 app_id 拿到可转发的后端。
//
// 名字是 Ensure 而不是 Resolve：TTL 到期后容器已被回收，
// 此时应当**按需冷启动**再转发，而不是给用户 503。
type Resolver interface {
	EnsureForGateway(ctx context.Context, appID string) (Target, error)
}

// Config 是网关配置。
type Config struct {
	Resolver Resolver
	// Touch 在每次成功转发后调用，用于**顺延应用的生命周期**（滑动 TTL）。
	// 可为空：为空时网关只读不写。
	Touch  func(ctx context.Context, appID string)
	Logger *slog.Logger
	// CacheTTL 是解析结果缓存时长。
	// 每个页面请求都要解析一次太浪费（一个页面几十个资源请求），
	// 而容器 IP 只在重建时变，几秒误差可以接受。
	CacheTTL time.Duration
}

// Gateway 是路径网关。
//
// 路径约定：/apps/<app_id>/<rest> → http://<container-ip>:<port>/<rest>
type Gateway struct {
	cfg   Config
	proxy *httputil.ReverseProxy
	mu    sync.RWMutex
	cache map[string]cacheEntry
	now   func() time.Time // 便于测试注入

	// touchedAt 记录每个应用上次「顺延生命周期」的时刻，用于节流。
	// 一个页面几十个资源请求，不节流就是几十次写库。
	touchMu   sync.Mutex
	touchedAt map[string]time.Time
}

// touchInterval 是顺延生命周期的节流间隔。
const touchInterval = 60 * time.Second

type cacheEntry struct {
	target  Target
	expires time.Time
	err     error
}

// 必须存在且不能被用户注册成 app_id 的路径段。
const (
	pathPrefix = "/apps/"
)

// New 创建网关。
func New(cfg Config) *Gateway {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	ttl := cfg.CacheTTL
	if ttl <= 0 {
		ttl = 10 * time.Second
	}
	g := &Gateway{
		cfg:       Config{Resolver: cfg.Resolver, Touch: cfg.Touch, Logger: logger, CacheTTL: ttl},
		cache:     make(map[string]cacheEntry),
		touchedAt: make(map[string]time.Time),
		now:       time.Now,
	}

	g.proxy = &httputil.ReverseProxy{
		// 不缓冲响应，保证 SSE / 流式输出能逐字下发。
		FlushInterval: -1,
		Director:      g.direct,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			logger.Warn("网关转发失败", "path", r.URL.Path, "err", err)
			writeError(w, http.StatusBadGateway, "upstream_unreachable",
				"应用容器暂时不可达，可能正在重启")
		},
	}
	return g
}

// ServeHTTP 实现 http.Handler。
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	appID, rest, err := splitPath(r.URL.Path)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "路径应为 /apps/<app_id>/")
		return
	}

	// 先处理「补斜杠」：这是纯路径重写，不需要知道后端在哪。
	// 若放到解析之后，应用不存在时会先返回 404，相对路径的页面永远打不开。
	if rest == "" && !strings.HasSuffix(r.URL.Path, "/") {
		http.Redirect(w, r, r.URL.Path+"/", http.StatusMovedPermanently)
		return
	}

	target, err := g.resolve(r.Context(), appID)
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, "app_not_found", "应用不存在")
		return
	case errors.Is(err, ErrStarting):
		// 冷启动比预期慢：告诉调用方「在启动，稍后重试」，而不是当成故障。
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "app_starting",
			"应用正在启动（已过期，正在按需唤醒），请稍后重试")
		return
	case errors.Is(err, ErrNotRunning):
		writeError(w, http.StatusServiceUnavailable, "app_not_running",
			"应用当前未运行（可能已停止或启动失败）")
		return
	case err != nil:
		g.cfg.Logger.Warn("网关解析失败", "app_id", appID, "err", err)
		writeError(w, http.StatusBadGateway, "resolve_failed", "解析应用后端失败")
		return
	}

	// 浏览器会把完整路径告诉应用：应用生成的绝对路径（/assets/x.js）依然会丢前缀，
	// 用 X-Forwarded-Prefix 提示应用（或中间件）自行拼接。
	r.Header.Set("X-Forwarded-Prefix", pathPrefix+appID)

	// 有人打开了页面 = 这个应用在被使用，生命周期按 TTL 往后顺延。
	g.touch(appID)

	g.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), targetKey{}, target)))
}

// direct 重写转发目标。
func (g *Gateway) direct(r *http.Request) {
	target, _ := r.Context().Value(targetKey{}).(Target)
	appID, rest, _ := splitPath(r.URL.Path)

	// 保留 query，只替换 path。
	r.URL.Path = "/" + rest
	r.URL.RawPath = ""
	if r.URL.Path == "/" && rest == "" {
		r.URL.Path = "/"
	}
	r.URL.Scheme = "http"
	r.URL.Host = net.JoinHostPort(target.IP, fmt.Sprint(target.Port))

	// Host 用容器自己的地址：多数精简静态服务器会校验 Host，
	// 传公网域名（deeptalk.peon.top）会被拒绝或生成错误的重定向。
	r.Host = r.URL.Host

	r.Header.Set("X-Forwarded-Host", firstNonEmpty(r.Header.Get("X-Forwarded-Host"), r.Host))
	r.Header.Set("X-Forwarded-Prefix", pathPrefix+appID)
}

// targetKey 是 context key 类型。
type targetKey struct{}

// resolve 带短 TTL 缓存地解析后端。
func (g *Gateway) resolve(ctx context.Context, appID string) (Target, error) {
	g.mu.RLock()
	entry, ok := g.cache[appID]
	g.mu.RUnlock()
	if ok && g.now().Before(entry.expires) {
		return entry.target, entry.err
	}

	target, err := g.cfg.Resolver.EnsureForGateway(ctx, appID)

	g.mu.Lock()
	// 失败也缓存，但只缓存很短时间：避免应用刚重启时被大量请求反复打 DB，
	// 又不至于让「修好了」要等一整个 TTL。
	ttl := g.cfg.CacheTTL
	if err != nil {
		ttl = time.Second
	}
	g.cache[appID] = cacheEntry{target: target, expires: g.now().Add(ttl), err: err}
	g.mu.Unlock()

	return target, err
}

// touch 顺延应用的生命周期（60 秒节流）。
//
// 节流不是优化，是必需：一个页面会带几十个资源请求，每个都写库既慢又无意义。
func (g *Gateway) touch(appID string) {
	if g.cfg.Touch == nil {
		return
	}
	now := g.now()

	g.touchMu.Lock()
	last, ok := g.touchedAt[appID]
	if ok && now.Sub(last) < touchInterval {
		g.touchMu.Unlock()
		return
	}
	g.touchedAt[appID] = now
	g.touchMu.Unlock()

	// 异步：不能让一次写库失败影响页面本身。
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		g.cfg.Touch(ctx, appID)
	}()
}

// splitPath 把 /apps/<id>/<rest> 拆成 app_id 与剩余路径。
func splitPath(p string) (appID, rest string, err error) {
	if !strings.HasPrefix(p, pathPrefix) {
		return "", "", fmt.Errorf("前缀不匹配")
	}
	trimmed := strings.TrimPrefix(p, pathPrefix)
	if trimmed == "" {
		return "", "", fmt.Errorf("缺少 app_id")
	}
	idx := strings.Index(trimmed, "/")
	if idx < 0 {
		return trimmed, "", nil
	}
	appID = trimmed[:idx]
	rest = trimmed[idx+1:]
	if appID == "" {
		return "", "", fmt.Errorf("缺少 app_id")
	}
	return appID, rest, nil
}

// writeError 输出 JSON 错误（与命令面同一个信封，便于排查）。
func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "msg": msg})
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// URL 把目标拼成 http URL（日志与测试用）。
func (t Target) URL() string {
	return "http://" + net.JoinHostPort(t.IP, fmt.Sprint(t.Port))
}
