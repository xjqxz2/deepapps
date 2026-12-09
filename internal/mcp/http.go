package mcp

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// HTTPConfig 是 MCP HTTP 端点的配置。
type HTTPConfig struct {
	// BaseURL / APIKey / Timeout 用于构造访问控制面的客户端。
	BaseURL string
	APIKey  string
	Timeout time.Duration
	// Version 自报版本。
	Version string
	Logger  *slog.Logger
}

// NewHTTPHandler 构造 MCP 的 streamable HTTP 处理器。
//
// 为什么用 HTTP 而不是 stdio：deepapps 的 MCP 只有 deeptalk 一个调用方，
// 且两者都是常驻服务。stdio 要求调用方去 spawn 子进程，服务间调用不该这么干；
// HTTP 端点让 deeptalk 用 SDK 客户端直接连，生命周期各自独立。
//
// owner 从请求头 X-Deepapps-Owner 取，**不来自工具参数**：
// deeptalk 为每个用户开一个会话，模型就无法通过参数越权。
func NewHTTPHandler(cfg HTTPConfig) http.Handler {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	h := &httpHandler{
		cfg:     cfg,
		logger:  logger,
		servers: make(map[uint64]*mcpsdk.Server),
	}
	// getServer 会在每个请求上被调用：同一个 owner 复用同一个 Server 实例，
	// 因为会话状态挂在 Server 上，每次新建会让会话对不上。
	h.streamable = mcpsdk.NewStreamableHTTPHandler(h.serverFor, &mcpsdk.StreamableHTTPOptions{
		Logger: logger,
	})

	mux := http.NewServeMux()
	mux.Handle("/mcp", h)
	// 方便探活：GET /mcp/healthz 返回 200，不参与 MCP 协议。
	mux.HandleFunc("/mcp/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	return mux
}

// httpHandler 负责鉴权、解析 owner，再把请求转给 SDK 的 streamable handler。
type httpHandler struct {
	cfg        HTTPConfig
	logger     *slog.Logger
	streamable *mcpsdk.StreamableHTTPHandler

	mu      sync.RWMutex
	servers map[uint64]*mcpsdk.Server
}

// ServeHTTP 做三件事：校验密钥、取 owner、交给 SDK。
func (h *httpHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 1) 密钥：与命令面同一个 key，内部调用也要验，避免同机其它进程乱调。
	if !h.authOK(r) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "缺少或错误的 X-Deepapps-Key")
		return
	}

	// 2) owner：必须是正整数。没有 owner 就无法做数据隔离，直接拒绝。
	owner, err := ownerFromRequest(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_owner", err.Error())
		return
	}

	// 3) 把 owner 放进 context，serverFor 会读它。
	ctx := context.WithValue(r.Context(), ownerKey{}, owner)
	h.streamable.ServeHTTP(w, r.WithContext(ctx))
}

// authOK 用常量时间比较，避免时序侧信道。
func (h *httpHandler) authOK(r *http.Request) bool {
	if h.cfg.APIKey == "" {
		return false
	}
	got := r.Header.Get("X-Deepapps-Key")
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(h.cfg.APIKey)) == 1
}

// serverFor 按 owner 返回（或创建）MCP server。
func (h *httpHandler) serverFor(r *http.Request) *mcpsdk.Server {
	owner, _ := r.Context().Value(ownerKey{}).(uint64)

	h.mu.RLock()
	srv, ok := h.servers[owner]
	h.mu.RUnlock()
	if ok {
		return srv
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	// 双重检查：并发首请求时不要建两个。
	if srv, ok := h.servers[owner]; ok {
		return srv
	}

	s := &Server{
		client: NewClient(ClientConfig{
			BaseURL: h.cfg.BaseURL,
			APIKey:  h.cfg.APIKey,
			Owner:   owner,
			Timeout: h.cfg.Timeout,
		}),
		logger: h.logger,
	}
	implVersion := h.cfg.Version
	if implVersion == "" {
		implVersion = "dev"
	}
	mcpServer := mcpsdk.NewServer(&mcpsdk.Implementation{
		Name:    "deepapps",
		Version: implVersion,
	}, &mcpsdk.ServerOptions{Instructions: serverInstructions})
	s.registerTools(mcpServer)

	h.servers[owner] = mcpServer
	h.logger.Info("MCP 会话已建立", "owner", owner)
	return mcpServer
}

// ownerKey 是 context key 类型（避免与其它包的 key 冲突）。
type ownerKey struct{}

// ownerFromRequest 从请求头解析 owner。
func ownerFromRequest(r *http.Request) (uint64, error) {
	raw := r.Header.Get("X-Deepapps-Owner")
	if raw == "" {
		return 0, fmt.Errorf("缺少 X-Deepapps-Owner 请求头")
	}
	owner, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || owner == 0 {
		return 0, fmt.Errorf("X-Deepapps-Owner 必须是正整数，收到 %q", raw)
	}
	return owner, nil
}

// writeError 输出与命令面一致的错误信封。
func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "msg": msg})
}
