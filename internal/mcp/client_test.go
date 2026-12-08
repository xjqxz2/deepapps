package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newTestControlPlane 起一个最小的假控制面，用于验证客户端行为。
func newTestControlPlane(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client := NewClient(ClientConfig{BaseURL: srv.URL, APIKey: "k-test", Owner: 42})
	return client, srv
}

// TestClientSendsAuthHeaders 覆盖鉴权头：owner 必须来自客户端配置，不能来自调用方参数。
func TestClientSendsAuthHeaders(t *testing.T) {
	var gotKey, gotOwner string
	client, _ := newTestControlPlane(t, func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("X-Deepapps-Key")
		gotOwner = r.Header.Get("X-Deepapps-Owner")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[],"total":0,"owner":42}`))
	})

	if _, err := client.ListApps(context.Background(), "", 0); err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	if gotKey != "k-test" {
		t.Fatalf("X-Deepapps-Key=%q", gotKey)
	}
	if gotOwner != "42" {
		t.Fatalf("X-Deepapps-Owner=%q", gotOwner)
	}
}

// TestClientMapsAPIError 覆盖 {code,msg} → APIError 的映射。
func TestClientMapsAPIError(t *testing.T) {
	client, _ := newTestControlPlane(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
		_, _ = w.Write([]byte(`{"code":"image_gone","msg":"镜像已被裁剪"}`))
	})

	_, err := client.GetApp(context.Background(), "app_x")
	if err == nil {
		t.Fatal("应返回错误")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("错误类型应为 *APIError，实际 %T", err)
	}
	if apiErr.Code != "image_gone" || apiErr.Status != http.StatusGone {
		t.Fatalf("解析错误码不对: %+v", apiErr)
	}
}

// TestClientUploadSetsContentLength 覆盖源码上传：必须带 Content-Length 且走 tar 类型。
func TestClientUploadSetsContentLength(t *testing.T) {
	var gotLen int64
	var gotType string
	client, _ := newTestControlPlane(t, func(w http.ResponseWriter, r *http.Request) {
		gotLen = r.ContentLength
		gotType = r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"revision":2,"source_bytes":3,"file_count":1,"status":"submitted"}`))
	})

	payload := []byte("abc")
	out, err := client.UploadSource(context.Background(), "app_x", strings.NewReader("abc"), int64(len(payload)))
	if err != nil {
		t.Fatalf("上传失败: %v", err)
	}
	if gotLen != 3 {
		t.Fatalf("Content-Length=%d，期望 3", gotLen)
	}
	if gotType != "application/x-tar" {
		t.Fatalf("Content-Type=%q", gotType)
	}
	var parsed struct {
		Revision uint32 `json:"revision"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil || parsed.Revision != 2 {
		t.Fatalf("响应解析不对: %s", string(out))
	}
}

// TestClientProbeTolerates503 覆盖探活：503 表示「HTTP 活着但 daemon 不可用」，仍算可达。
func TestClientProbeTolerates503(t *testing.T) {
	client, _ := newTestControlPlane(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"status":"degraded","docker":"down"}`))
	})
	if err := client.Probe(context.Background()); err != nil {
		t.Fatalf("503 应视为可达，实际 %v", err)
	}
}

// TestClientProbeFailsOn401 覆盖探活失败：鉴权错误必须暴露出来。
func TestClientProbeFailsOn401(t *testing.T) {
	client, _ := newTestControlPlane(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":"unauthorized","msg":"密钥错误"}`))
	})
	if err := client.Probe(context.Background()); err == nil {
		t.Fatal("401 应视为不可达")
	}
}

// TestClientLifecycleRejectsUnknownAction 覆盖动作白名单：防止拼出任意路径。
func TestClientLifecycleRejectsUnknownAction(t *testing.T) {
	client, _ := newTestControlPlane(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("不该发出请求，收到 %s", r.URL.Path)
	})
	if _, err := client.Lifecycle(context.Background(), "app_x", "../../etc/passwd"); err == nil {
		t.Fatal("未知动作应被拒绝")
	}
}
