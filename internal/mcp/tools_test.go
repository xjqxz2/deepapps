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

// newSession 用 SDK 的内存传输把「客户端 ↔ server ↔ 假控制面」串起来。
//
// 这样测的是真实协议往返（工具注册、参数 schema、结果序列化），
// 而不是直接调 handler——后者会漏掉「schema 写错导致模型传不进参数」这类问题。
func newSession(t *testing.T, handler http.HandlerFunc) *mcpsdk.ClientSession {
	t.Helper()

	backend := httptest.NewServer(handler)
	t.Cleanup(backend.Close)

	s := &Server{
		client: NewClient(ClientConfig{BaseURL: backend.URL, APIKey: "k", Owner: 42}),
		logger: nil,
	}

	serverTransport, clientTransport := mcpsdk.NewInMemoryTransports()
	mcpServer := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "deepapps-test", Version: "test"}, nil)
	s.registerTools(mcpServer)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = mcpServer.Run(ctx, serverTransport) }()

	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "probe", Version: "1"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("连接失败: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// callTool 调用一个工具并返回文本结果。
func callTool(t *testing.T, session *mcpsdk.ClientSession, name string, args any) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("调用 %s 失败: %v", name, err)
	}
	if len(res.Content) == 0 {
		t.Fatalf("%s 没有返回内容", name)
	}
	text, ok := res.Content[0].(*mcpsdk.TextContent)
	if !ok {
		t.Fatalf("%s 返回的不是文本内容", name)
	}
	return text.Text, res.IsError
}

// TestToolsRegistered 覆盖工具清单：数量与命名前缀。
func TestToolsRegistered(t *testing.T) {
	session := newSession(t, func(w http.ResponseWriter, r *http.Request) {})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("列工具失败: %v", err)
	}

	names := map[string]bool{}
	for _, tool := range res.Tools {
		names[tool.Name] = true
		if !strings.HasPrefix(tool.Name, "app_") {
			t.Fatalf("工具名应统一 app_ 前缀：%s", tool.Name)
		}
		if strings.TrimSpace(tool.Description) == "" {
			t.Fatalf("工具 %s 缺描述（模型靠描述决定是否调用）", tool.Name)
		}
	}

	want := []string{
		"app_list", "app_get", "app_create", "app_put_files", "app_deploy",
		"app_build_status", "app_start", "app_stop", "app_restart",
		"app_rollback", "app_logs", "app_delete", "app_reconcile", "app_request",
	}
	for _, name := range want {
		if !names[name] {
			t.Fatalf("缺少工具 %s，实际：%v", name, names)
		}
	}
	if len(names) != len(want) {
		t.Fatalf("工具数=%d，期望 %d", len(names), len(want))
	}
}

// TestToolAppList 覆盖一次完整的协议往返：参数 → HTTP → JSON 结果。
func TestToolAppList(t *testing.T) {
	session := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/apps" {
			t.Errorf("路径=%s", r.URL.Path)
		}
		if r.URL.Query().Get("owner") != "42" {
			t.Errorf("owner 参数=%q", r.URL.Query().Get("owner"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"owner":42,"total":1,"items":[{"id":"app_1","status":"running"}]}`))
	})

	text, isErr := callTool(t, session, "app_list", map[string]any{})
	if isErr {
		t.Fatalf("不应是错误结果: %s", text)
	}
	if !strings.Contains(text, `"app_1"`) {
		t.Fatalf("结果里应含应用 ID: %s", text)
	}
}

// TestToolDeleteRequiresConfirm 覆盖删除保护：没有 confirm 直接拒绝，且**不发请求**。
func TestToolDeleteRequiresConfirm(t *testing.T) {
	hit := false
	session := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		hit = true
	})

	text, isErr := callTool(t, session, "app_delete", map[string]any{"app_id": "app_1"})
	if !isErr {
		t.Fatal("未确认的删除应返回错误结果")
	}
	if hit {
		t.Fatal("未确认时不应调用后端")
	}
	if !strings.Contains(text, "confirm") {
		t.Fatalf("错误提示应告诉模型要传 confirm: %s", text)
	}
}

// TestToolDeleteWithConfirm 覆盖确认后的删除。
func TestToolDeleteWithConfirm(t *testing.T) {
	session := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("方法=%s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"app_1","deleted":true,"removed":{"containers":1,"volumes":1,"images":1,"source_dirs":1}}`))
	})

	text, isErr := callTool(t, session, "app_delete", map[string]any{"app_id": "app_1", "confirm": true})
	if isErr {
		t.Fatalf("不应是错误结果: %s", text)
	}
	if !strings.Contains(text, `"deleted"`) {
		t.Fatalf("结果应含 deleted 字段: %s", text)
	}
}

// TestToolCreatePayload 覆盖建应用参数透传：模型没给的可选字段不应被塞成零值。
func TestToolCreatePayload(t *testing.T) {
	var payload map[string]any
	session := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&payload)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"app_new","status":"stopped"}`))
	})

	text, isErr := callTool(t, session, "app_create", map[string]any{
		"name": "演示站",
		"kind": "static",
	})
	if isErr {
		t.Fatalf("不应是错误结果: %s", text)
	}
	if payload["name"] != "演示站" || payload["kind"] != "static" {
		t.Fatalf("透传参数不对: %v", payload)
	}
	if _, exists := payload["memory_mb"]; exists {
		t.Fatalf("未指定的可选字段不应出现: %v", payload)
	}
	if _, exists := payload["base_image"]; exists {
		t.Fatal("base_image 不应由 MCP 透传（白名单在服务端）")
	}
}

// TestToolErrorCarriesCode 覆盖错误码透传：模型要能看到 image_gone 才能判断下一步。
func TestToolErrorCarriesCode(t *testing.T) {
	session := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
		_, _ = w.Write([]byte(`{"code":"image_gone","msg":"镜像已被裁剪"}`))
	})

	text, isErr := callTool(t, session, "app_rollback", map[string]any{"app_id": "app_1", "revision": 1})
	if !isErr {
		t.Fatal("应返回错误结果")
	}
	if !strings.Contains(text, "image_gone") {
		t.Fatalf("错误文本应包含错误码: %s", text)
	}
	// 针对 image_gone 应给出可执行提示。
	if !strings.Contains(text, "重新部署") {
		t.Fatalf("应给出恢复建议: %s", text)
	}
}

// TestToolPutFilesUploads 覆盖 app_put_files：把文件列表打成 tar 上传。
func TestToolPutFilesUploads(t *testing.T) {
	var gotContentType string
	var gotLen int64
	session := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		gotContentType = r.Header.Get("Content-Type")
		gotLen = r.ContentLength
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"revision":3,"source_bytes":10,"file_count":1,"status":"submitted"}`))
	})

	text, isErr := callTool(t, session, "app_put_files", map[string]any{
		"app_id": "app_1",
		"files": []map[string]any{
			{"path": "index.html", "content": "<h1>x</h1>"},
		},
	})
	if isErr {
		t.Fatalf("不应是错误结果: %s", text)
	}
	if gotContentType != "application/x-tar" {
		t.Fatalf("Content-Type=%q", gotContentType)
	}
	if gotLen <= 0 {
		t.Fatalf("Content-Length 应大于 0，实际 %d", gotLen)
	}
	if !strings.Contains(text, `"revision"`) {
		t.Fatalf("结果应含 revision: %s", text)
	}
}

// TestToolRejectsTraversalViaFiles 覆盖通过工具参数做路径穿越：必须被挡在 MCP 侧。
func TestToolRejectsTraversalViaFiles(t *testing.T) {
	session := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("非法路径不应到达后端")
	})

	text, isErr := callTool(t, session, "app_put_files", map[string]any{
		"app_id": "app_1",
		"files": []map[string]any{
			{"path": "../../etc/passwd", "content": "x"},
		},
	})
	if !isErr {
		t.Fatalf("路径穿越应被拒绝: %s", text)
	}
}

// TestToolAppRequest 覆盖应用通道：把请求送进应用并带回状态码与响应体。
func TestToolAppRequest(t *testing.T) {
	var gotPath string
	var payload map[string]any
	session := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&payload)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":200,"body":"{\"sum\":3}","base64":false,"bytes":11}`))
	})

	text, isErr := callTool(t, session, "app_request", map[string]any{
		"app_id": "app_1",
		"method": "POST",
		"path":   "/api/sum",
		"body":   `{"a":1,"b":2}`,
	})
	if isErr {
		t.Fatalf("不应是错误结果: %s", text)
	}
	if gotPath != "/v1/apps/app_1/invoke" {
		t.Fatalf("请求路径=%q", gotPath)
	}
	if payload["path"] != "/api/sum" || payload["method"] != "POST" {
		t.Fatalf("透传参数不对: %v", payload)
	}
	if !strings.Contains(text, "sum") {
		t.Fatalf("结果应含应用返回内容: %s", text)
	}
}

// TestToolAppRequestOmitsEmpty 覆盖可选参数：没给的不该塞空值进去。
func TestToolAppRequestOmitsEmpty(t *testing.T) {
	var payload map[string]any
	session := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&payload)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":200}`))
	})

	if _, isErr := callTool(t, session, "app_request", map[string]any{"app_id": "app_1"}); isErr {
		t.Fatal("不应是错误结果")
	}
	for _, k := range []string{"method", "path", "headers", "body", "timeout_ms"} {
		if _, ok := payload[k]; ok {
			t.Fatalf("未指定的 %q 不应出现: %v", k, payload)
		}
	}
}

// TestToolDeployWaitsForAppRunning 覆盖一个真实踩到的缺陷：
// 构建状态变成 built 时，容器可能还在起（Python 首次拉基础镜像要十几秒），
// 此时 app_deploy 若直接返回，会给出 status=building、success=false，让模型误判失败。
//
// 这个用例让假控制面前两次返回 building、第三次返回 running，断言最终 success=true。
func TestToolDeployWaitsForAppRunning(t *testing.T) {
	detailCalls := 0
	session := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/build"):
			_, _ = w.Write([]byte(`{"build_id":"bld_1","revision":1,"status":"building"}`))
		case strings.Contains(r.URL.Path, "/builds/"):
			// 构建阶段立刻完成
			_, _ = w.Write([]byte(`{"id":"bld_1","status":"built","revision":1}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/apps/"):
			detailCalls++
			if detailCalls < 3 {
				_, _ = w.Write([]byte(`{"app":{"id":"app_1","status":"building","revision":1}}`))
				return
			}
			_, _ = w.Write([]byte(`{"app":{"id":"app_1","status":"running","revision":1,"slug":"calc"},` +
				`"container":{"name":"app-1","state":"running","ip":"172.28.0.2","port":8080}}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	})

	text, isErr := callTool(t, session, "app_deploy", map[string]any{"app_id": "app_1"})
	if isErr {
		t.Fatalf("不应是错误结果: %s", text)
	}
	if !strings.Contains(text, `"success":true`) {
		t.Fatalf("应等到 running 再返回，实际: %s", text)
	}
	if detailCalls < 3 {
		t.Fatalf("详情查询次数=%d，说明没有真正等待应用启动", detailCalls)
	}
}

// TestToolDeployReportsFailureWhenAppFails 覆盖「构建成功但应用起不来」。
func TestToolDeployReportsFailureWhenAppFails(t *testing.T) {
	session := newSession(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/build"):
			_, _ = w.Write([]byte(`{"build_id":"bld_2","revision":1}`))
		case strings.Contains(r.URL.Path, "/builds/"):
			_, _ = w.Write([]byte(`{"id":"bld_2","status":"built","revision":1}`))
		default:
			_, _ = w.Write([]byte(`{"app":{"id":"app_1","status":"failed","last_error":"容器未保持运行"}}`))
		}
	})

	text, isErr := callTool(t, session, "app_deploy", map[string]any{"app_id": "app_1"})
	if isErr {
		t.Fatalf("不应是协议错误: %s", text)
	}
	if !strings.Contains(text, `"success":false`) || !strings.Contains(text, "容器未保持运行") {
		t.Fatalf("应返回失败原因，实际: %s", text)
	}
}
