package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const testKey = "k-mcp-http-test"

// headerTransport 给每个请求加上鉴权头。
// deeptalk 侧也是这么做的（把 key 与 owner 放在 transport 上，而不是每个工具参数里）。
type headerTransport struct {
	base  http.RoundTripper
	key   string
	owner string
}

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	if t.key != "" {
		clone.Header.Set("X-Deepapps-Key", t.key)
	}
	if t.owner != "" {
		clone.Header.Set("X-Deepapps-Owner", t.owner)
	}
	return t.base.RoundTrip(clone)
}

// newHTTPTestServer 起一个 MCP HTTP 端点 + 假控制面。
func newHTTPTestServer(t *testing.T, cpHandler http.HandlerFunc) *httptest.Server {
	t.Helper()
	cp := httptest.NewServer(cpHandler)
	t.Cleanup(cp.Close)

	handler := NewHTTPHandler(HTTPConfig{
		BaseURL: cp.URL,
		APIKey:  testKey,
		Timeout: 10 * time.Second,
		Version: "v-test",
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// connect 用 SDK 的 streamable 客户端连上去（deeptalk 的真实用法）。
func connect(t *testing.T, endpoint, key, owner string) *mcpsdk.ClientSession {
	t.Helper()
	httpClient := &http.Client{
		Transport: headerTransport{base: http.DefaultTransport, key: key, owner: owner},
	}
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "deeptalk-sim", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)

	session, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{
		Endpoint:   endpoint,
		HTTPClient: httpClient,
		// 只要请求-响应，不需要服务端主动推送，省一条常驻 SSE 连接。
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// TestHTTPMCPEndToEnd 覆盖 deeptalk 的真实用法：HTTP 连接 → 列工具 → 调工具。
func TestHTTPMCPEndToEnd(t *testing.T) {
	var gotOwner string
	srv := newHTTPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotOwner = r.Header.Get("X-Deepapps-Owner")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"owner":42,"total":0,"items":[]}`))
	})

	session := connect(t, srv.URL+"/mcp", testKey, "42")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("列工具失败: %v", err)
	}
	if len(tools.Tools) != 14 {
		t.Fatalf("工具数=%d，期望 14", len(tools.Tools))
	}

	res, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: "app_list", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	text := res.Content[0].(*mcpsdk.TextContent).Text
	if !strings.Contains(text, `"owner":42`) {
		t.Fatalf("结果不对: %s", text)
	}
	// owner 必须来自请求头，而不是工具参数
	if gotOwner != "42" {
		t.Fatalf("控制面收到的 owner=%q，期望 42", gotOwner)
	}
}

// TestHTTPMCPRejectsBadKey 覆盖鉴权：没 key / 错 key 都是 401。
func TestHTTPMCPRejectsBadKey(t *testing.T) {
	srv := newHTTPTestServer(t, func(w http.ResponseWriter, r *http.Request) {})

	cases := map[string]string{
		"无 key":  "",
		"错误 key": "wrong-key",
	}
	for name, key := range cases {
		t.Run(name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader("{}"))
			req.Header.Set("X-Deepapps-Owner", "42")
			if key != "" {
				req.Header.Set("X-Deepapps-Key", key)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("请求失败: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("状态码=%d，期望 401", resp.StatusCode)
			}
		})
	}
}

// TestHTTPMCPRequiresOwner 覆盖 owner 缺失/非法：必须 400，不能默默当成 0。
func TestHTTPMCPRequiresOwner(t *testing.T) {
	srv := newHTTPTestServer(t, func(w http.ResponseWriter, r *http.Request) {})

	for _, owner := range []string{"", "abc", "0", "-1"} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader("{}"))
		req.Header.Set("X-Deepapps-Key", testKey)
		if owner != "" {
			req.Header.Set("X-Deepapps-Owner", owner)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("owner=%q 状态码=%d，期望 400", owner, resp.StatusCode)
		}
	}
}

// TestHTTPMCPOwnerIsolation 覆盖隔离：两个 owner 各自只看到自己的应用。
func TestHTTPMCPOwnerIsolation(t *testing.T) {
	srv := newHTTPTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		owner := r.Header.Get("X-Deepapps-Owner")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"owner":` + owner + `,"total":1,"items":[{"id":"app_of_` + owner + `"}]}`))
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for _, owner := range []string{"7", "9"} {
		session := connect(t, srv.URL+"/mcp", testKey, owner)
		res, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: "app_list", Arguments: map[string]any{}})
		if err != nil {
			t.Fatalf("owner=%s 调用失败: %v", owner, err)
		}
		text := res.Content[0].(*mcpsdk.TextContent).Text
		if !strings.Contains(text, "app_of_"+owner) {
			t.Fatalf("owner=%s 看到的是别人的数据: %s", owner, text)
		}
	}
}

// TestHTTPMCPHealthz 覆盖探活端点（不参与 MCP 协议，方便 deeptalk 启动时探测）。
func TestHTTPMCPHealthz(t *testing.T) {
	srv := newHTTPTestServer(t, func(w http.ResponseWriter, r *http.Request) {})
	resp, err := http.Get(srv.URL + "/mcp/healthz")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码=%d", resp.StatusCode)
	}
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body["status"] != "ok" {
		t.Fatalf("响应不对: %v", body)
	}
}
