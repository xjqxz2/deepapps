package app

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// invokeStack 建一个「应用已在运行」的场景，并把容器地址指到真实的 httptest 后端。
//
// 为什么这么绕：ResolveRunning 以 Docker 实况为准，而假引擎给的 IP（172.28.x）
// 在测试机上是不可达的。把假容器的 IP 改成 127.0.0.1、端口改成后端端口，
// 整条链路（查库 → inspect → 发请求）就是真的在跑。
func invokeStack(t *testing.T, handler http.HandlerFunc) (*testStack, *App, *httptest.Server) {
	t.Helper()

	be := httptest.NewServer(handler)
	t.Cleanup(be.Close)

	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(be.URL, "http://"))
	if err != nil {
		t.Fatalf("解析后端地址: %v", err)
	}
	var port int
	for _, c := range portStr {
		port = port*10 + int(c-'0')
	}

	st := newStack(t)
	a := st.createApp(t, "invoke-app")
	rev := st.publishRevision(t, a)
	st.deployRevision(t, a, rev)

	// 改端口与容器 IP：模拟「容器就在 127.0.0.1:port 上」。
	if err := st.db.Model(&App{}).Where("id = ?", a.ID).Update("port", port).Error; err != nil {
		t.Fatalf("改端口: %v", err)
	}
	st.engine.Containers[a.ContainerName].IP = "127.0.0.1"

	reloaded, err := dalGetByID(context.Background(), st.db, a.ID)
	if err != nil {
		t.Fatalf("重载应用: %v", err)
	}
	return st, reloaded, be
}

// TestInvokeSuccess 覆盖正常调用：方法、路径、body、query 都送到应用。
func TestInvokeSuccess(t *testing.T) {
	var gotMethod, gotPath, gotBody, gotHeader string
	st, a, _ := invokeStack(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotHeader = r.Header.Get("X-Client")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sum":3}`))
	})

	res, err := st.apps.Invoke(context.Background(), 42, a.ID, InvokeRequest{
		Method:  "POST",
		Path:    "/api/sum",
		Body:    `{"a":1,"b":2}`,
		Headers: map[string]string{"X-Client": "agent"},
	})
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("状态码=%d", res.Status)
	}
	if gotMethod != "POST" || gotPath != "/api/sum" {
		t.Fatalf("应用收到 %s %s", gotMethod, gotPath)
	}
	if gotBody != `{"a":1,"b":2}` {
		t.Fatalf("应用收到 body=%q", gotBody)
	}
	if gotHeader != "agent" {
		t.Fatalf("自定义头没传到: %q", gotHeader)
	}
	if !strings.Contains(res.Body, `"sum":3`) {
		t.Fatalf("响应体=%q", res.Body)
	}
	if res.Base64 {
		t.Fatal("文本响应不应转 base64")
	}
}

// TestInvokeDefaultMethodAndPath 覆盖默认值：不传方法/路径时按 GET / 处理。
func TestInvokeDefaultMethodAndPath(t *testing.T) {
	var gotMethod, gotPath string
	st, a, _ := invokeStack(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_, _ = w.Write([]byte("ok"))
	})

	if _, err := st.apps.Invoke(context.Background(), 42, a.ID, InvokeRequest{}); err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/" {
		t.Fatalf("默认应为 GET /，实际 %s %s", gotMethod, gotPath)
	}
}

// TestInvokeBinaryResponse 覆盖二进制响应：转 base64，避免模型读到乱码。
func TestInvokeBinaryResponse(t *testing.T) {
	st, a, _ := invokeStack(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0xff})
	})

	res, err := st.apps.Invoke(context.Background(), 42, a.ID, InvokeRequest{Path: "/logo.png"})
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if !res.Base64 {
		t.Fatal("二进制响应应标记 base64")
	}
	if res.Body == "" {
		t.Fatal("body 不应为空")
	}
}

// TestInvokeRejectsCrossOwner 覆盖越权：别人的应用一律「不存在」。
func TestInvokeRejectsCrossOwner(t *testing.T) {
	st, a, _ := invokeStack(t, func(w http.ResponseWriter, r *http.Request) {})

	_, err := st.apps.Invoke(context.Background(), 99, a.ID, InvokeRequest{})
	if !isErr(err, ErrNotFound) {
		t.Fatalf("越权应返回 ErrNotFound，实际 %v", err)
	}
}

// TestInvokeRejectsFailedApp 覆盖失败的应用：不能盲目冷启动，需要重新部署。
//
// 注意 stopped / recycled 不在此列——它们会在调用时被自动拉起（见 coldstart_test）。
func TestInvokeRejectsFailedApp(t *testing.T) {
	st, a, _ := invokeStack(t, func(w http.ResponseWriter, r *http.Request) {})
	if err := st.db.Model(&App{}).Where("id = ?", a.ID).Update("status", StatusFailed).Error; err != nil {
		t.Fatalf("改状态: %v", err)
	}

	_, err := st.apps.Invoke(context.Background(), 42, a.ID, InvokeRequest{})
	if !isErr(err, ErrNotRunning) {
		t.Fatalf("应返回 ErrNotRunning，实际 %v", err)
	}
}

// TestInvokeRejectsBadInput 覆盖参数校验：这些都是 agent 容易写错的形式。
func TestInvokeRejectsBadInput(t *testing.T) {
	st, a, _ := invokeStack(t, func(w http.ResponseWriter, r *http.Request) {})

	cases := []struct {
		name string
		req  InvokeRequest
	}{
		{"绝对 URL", InvokeRequest{Path: "http://evil.example/x"}},
		{"协议相对", InvokeRequest{Path: "//evil.example/x"}},
		{"无前导斜杠", InvokeRequest{Path: "api/sum"}},
		{"换行注入", InvokeRequest{Path: "/x\r\nHost: evil"}},
		{"非法方法", InvokeRequest{Method: "TRACE"}},
		{"非法方法2", InvokeRequest{Method: "CONNECT"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := st.apps.Invoke(context.Background(), 42, a.ID, tc.req); !isErr(err, ErrInvalidInvoke) {
				t.Fatalf("应返回 ErrInvalidInvoke，实际 %v", err)
			}
		})
	}
}

// TestInvokeTruncatesLargeResponse 覆盖响应体上限：避免一次调用把内存吃光。
func TestInvokeTruncatesLargeResponse(t *testing.T) {
	st, a, _ := invokeStack(t, func(w http.ResponseWriter, r *http.Request) {
		big := make([]byte, invokeMaxRespBody+1024)
		for i := range big {
			big[i] = 'a'
		}
		_, _ = w.Write(big)
	})

	res, err := st.apps.Invoke(context.Background(), 42, a.ID, InvokeRequest{Path: "/big"})
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if !res.Truncated {
		t.Fatal("超限响应应标记 truncated")
	}
	if len(res.Body) != invokeMaxRespBody {
		t.Fatalf("截断后长度=%d，期望 %d", len(res.Body), invokeMaxRespBody)
	}
}

// TestInvokeDoesNotFollowRedirect 覆盖重定向：跟过去等于允许跳到任意外部地址。
func TestInvokeDoesNotFollowRedirect(t *testing.T) {
	st, a, _ := invokeStack(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://evil.example/steal", http.StatusFound)
	})

	res, err := st.apps.Invoke(context.Background(), 42, a.ID, InvokeRequest{Path: "/go"})
	if err != nil {
		t.Fatalf("调用失败: %v", err)
	}
	if res.Status != http.StatusFound {
		t.Fatalf("应原样返回 302，实际 %d", res.Status)
	}
	if loc := res.Headers["Location"]; !strings.Contains(loc, "evil.example") {
		t.Fatalf("Location 头应透传，实际 %q", loc)
	}
}
