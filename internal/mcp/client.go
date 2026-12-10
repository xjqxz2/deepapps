// Package mcp 实现 deepapps 的 MCP server。
//
// 形态：`deepapps mcp` 子命令，走 stdio 传输，由 MCP 客户端（编辑器 / agent 宿主）拉起。
//
// 为什么通过 HTTP 调控制面，而不是直接调 internal 服务：
//  1. **不留第二条绕过路径**。白名单、限额、owner 隔离、状态机都在服务端实现一次；
//     如果 MCP 直接调 internal，迟早会出现「MCP 能建 ubuntu 镜像」这种洞。
//  2. MCP 客户端可以跑在开发机上，指向远端 daemon。
//  3. owner 由进程环境变量固定，模型无法在工具参数里跨用户操作。
//
// 因此这个包只做两件事：把 HTTP 接口翻译成工具，把结果整理成模型能读的 JSON。
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ClientConfig 是 MCP server 连接控制面所需的配置。
type ClientConfig struct {
	BaseURL string // 控制面地址，例如 http://127.0.0.1:9823
	APIKey  string // 调用方密钥（X-Deepapps-Key）
	Owner   uint64 // 归属用户；工具参数里不允许覆盖
	Timeout time.Duration
}

// Client 是控制面的薄客户端。
//
// 只做「发请求 + 解析错误 + 原样透传响应 JSON」：
// 出参结构由服务端定义（见 SPEC），这里再定义一遍 DTO 只会产生漂移。
type Client struct {
	baseURL string
	apiKey  string
	owner   uint64
	http    *http.Client
}

// APIError 是控制面返回的 {code, msg}。
type APIError struct {
	Code   string // 稳定错误码，例如 image_gone
	Msg    string // 人可读说明
	Status int    // HTTP 状态码
}

// Error 让 APIError 实现 error，并把 code 带上——模型看到 code 才能判断能不能重试。
func (e *APIError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("HTTP %d: %s", e.Status, e.Msg)
	}
	return fmt.Sprintf("%s（HTTP %d）: %s", e.Code, e.Status, e.Msg)
}

// NewClient 创建客户端。
func NewClient(cfg ClientConfig) *Client {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	timeout := cfg.Timeout
	if timeout <= 0 {
		// 部署/回滚要等健康检查，给足时间；单次 API 调用不会真的用满。
		timeout = 180 * time.Second
	}
	return &Client{
		baseURL: base,
		apiKey:  cfg.APIKey,
		owner:   cfg.Owner,
		http:    &http.Client{Timeout: timeout},
	}
}

// Owner 返回本进程绑定的 owner（工具出参里会带上，便于模型确认作用域）。
func (c *Client) Owner() uint64 { return c.owner }

// call 发一次请求，成功时把响应体写进 out。
//
// 关键点：`X-Deepapps-Owner` 由客户端统一注入，**不来自工具参数**，
// 模型无法通过参数越权访问别人的应用。
func (c *Client) call(ctx context.Context, method, path string, body io.Reader, contentType string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return fmt.Errorf("构造请求: %w", err)
	}
	req.Header.Set("X-Deepapps-Key", c.apiKey)
	req.Header.Set("X-Deepapps-Owner", strconv.FormatUint(c.owner, 10))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("请求控制面失败（%s %s）: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if readErr != nil {
		return fmt.Errorf("读取响应: %w", readErr)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := &APIError{Status: resp.StatusCode}
		if err := json.Unmarshal(raw, apiErr); err != nil {
			apiErr.Msg = strings.TrimSpace(string(raw))
		}
		return apiErr
	}

	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("解析响应: %w", err)
	}
	return nil
}

// callJSON 用 JSON body 调用。
func (c *Client) callJSON(ctx context.Context, method, path string, payload any, out any) error {
	var body io.Reader
	if payload != nil {
		buf, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("序列化请求: %w", err)
		}
		body = bytes.NewReader(buf)
	}
	return c.call(ctx, method, path, body, "application/json", out)
}

// ListApps 列出当前 owner 的应用。status 可空；limit 为 0 时用服务端默认。
func (c *Client) ListApps(ctx context.Context, status string, limit int) (json.RawMessage, error) {
	q := url.Values{}
	q.Set("owner", strconv.FormatUint(c.owner, 10))
	if status != "" {
		q.Set("status", status)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out json.RawMessage
	err := c.call(ctx, http.MethodGet, "/v1/apps?"+q.Encode(), nil, "", &out)
	return out, err
}

// GetApp 取应用详情（容器状态、IP、端口、stats、版本历史）。
func (c *Client) GetApp(ctx context.Context, id string) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.call(ctx, http.MethodGet, "/v1/apps/"+url.PathEscape(id), nil, "", &out)
	return out, err
}

// CreateApp 创建应用。
func (c *Client) CreateApp(ctx context.Context, payload map[string]any) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.callJSON(ctx, http.MethodPost, "/v1/apps", payload, &out)
	return out, err
}

// UploadSource 上传源码 tar 流，返回新分配的 revision。
func (c *Client) UploadSource(ctx context.Context, id string, tarStream io.Reader, size int64) (json.RawMessage, error) {
	// 这里手动构造请求：要设置 Content-Length，避免控制面按 chunked 收流。
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		c.baseURL+"/v1/apps/"+url.PathEscape(id)+"/source", io.NopCloser(tarStream))
	if err != nil {
		return nil, fmt.Errorf("构造上传请求: %w", err)
	}
	req.ContentLength = size
	req.Header.Set("X-Deepapps-Key", c.apiKey)
	req.Header.Set("X-Deepapps-Owner", strconv.FormatUint(c.owner, 10))
	req.Header.Set("Content-Type", "application/x-tar")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("上传源码失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := &APIError{Status: resp.StatusCode}
		if json.Unmarshal(raw, apiErr) != nil {
			apiErr.Msg = strings.TrimSpace(string(raw))
		}
		return nil, apiErr
	}
	return json.RawMessage(raw), nil
}

// Deploy 触发部署（异步），返回 build_id。
func (c *Client) Deploy(ctx context.Context, id string, revision uint32) (json.RawMessage, error) {
	payload := map[string]any{}
	if revision > 0 {
		payload["revision"] = revision
	}
	var out json.RawMessage
	err := c.callJSON(ctx, http.MethodPost, "/v1/apps/"+url.PathEscape(id)+"/build", payload, &out)
	return out, err
}

// BuildStatus 查构建结果与日志尾部。
func (c *Client) BuildStatus(ctx context.Context, id, buildID string) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.call(ctx, http.MethodGet,
		"/v1/apps/"+url.PathEscape(id)+"/builds/"+url.PathEscape(buildID), nil, "", &out)
	return out, err
}

// 生命周期动作。
const (
	actionStart   = "start"
	actionStop    = "stop"
	actionRestart = "restart"
)

// Lifecycle 执行 start / stop / restart。
func (c *Client) Lifecycle(ctx context.Context, id, action string) (json.RawMessage, error) {
	switch action {
	case actionStart, actionStop, actionRestart:
	default:
		return nil, fmt.Errorf("不支持的动作 %q", action)
	}
	var out json.RawMessage
	err := c.callJSON(ctx, http.MethodPost,
		"/v1/apps/"+url.PathEscape(id)+"/"+action, map[string]any{}, &out)
	return out, err
}

// Rollback 回滚到指定历史版本。
func (c *Client) Rollback(ctx context.Context, id string, revision uint32) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.callJSON(ctx, http.MethodPost, "/v1/apps/"+url.PathEscape(id)+"/rollback",
		map[string]any{"revision": revision}, &out)
	return out, err
}

// Logs 读容器日志尾部。
func (c *Client) Logs(ctx context.Context, id string, tail int) (json.RawMessage, error) {
	if tail <= 0 {
		tail = 200
	}
	var out json.RawMessage
	err := c.call(ctx, http.MethodGet,
		"/v1/apps/"+url.PathEscape(id)+"/logs?tail="+strconv.Itoa(tail), nil, "", &out)
	return out, err
}

// Delete 删除应用。
func (c *Client) Delete(ctx context.Context, id string) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.call(ctx, http.MethodDelete, "/v1/apps/"+url.PathEscape(id), nil, "", &out)
	return out, err
}

// Invoke 在应用容器里执行一次 HTTP 调用（应用通道）。
func (c *Client) Invoke(ctx context.Context, id string, payload map[string]any) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.callJSON(ctx, http.MethodPost, "/v1/apps/"+url.PathEscape(id)+"/invoke", payload, &out)
	return out, err
}

// Reconcile 强制与 Docker 实况对齐。
func (c *Client) Reconcile(ctx context.Context) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.callJSON(ctx, http.MethodPost, "/v1/reconcile", map[string]any{}, &out)
	return out, err
}

// Probe 只判断「控制面 HTTP 是否活着」。
//
// /healthz 在 Docker daemon 不可达时返回 503（这是对的：它反映的是整体健康），
// 但 MCP 启动探活只关心能不能连上服务端，所以 503 也算「可达」，
// 否则日志会天天误报「控制面不可达」，掩盖真正的问题。
func (c *Client) Probe(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	// 200 = 健康；503 = HTTP 活着但 daemon 不可用。两种都算「可达」。
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusServiceUnavailable {
		return nil
	}
	return fmt.Errorf("控制面返回 HTTP %d", resp.StatusCode)
}

// Health 检查控制面与 daemon 状态（工具前置探活用）。
func (c *Client) Health(ctx context.Context) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.call(ctx, http.MethodGet, "/healthz", nil, "", &out)
	return out, err
}
