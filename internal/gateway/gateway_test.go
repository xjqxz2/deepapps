package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeResolver 是可编程的解析器。
type fakeResolver struct {
	target Target
	err    error
	calls  int
}

func (f *fakeResolver) EnsureForGateway(ctx context.Context, appID string) (Target, error) {
	f.calls++
	return f.target, f.err
}

// backend 起一个真实的后端，验证请求真的被转发过去。
func backend(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// targetOf 把 httptest 服务的地址拆成 Target。
func targetOf(t *testing.T, srv *httptest.Server) Target {
	t.Helper()
	host := strings.TrimPrefix(srv.URL, "http://")
	ip, portStr, ok := strings.Cut(host, ":")
	if !ok {
		t.Fatalf("地址格式不对: %s", srv.URL)
	}
	port := 0
	for _, c := range portStr {
		port = port*10 + int(c-'0')
	}
	return Target{IP: ip, Port: port, Status: "running"}
}

// TestSplitPath 覆盖路径拆分。
func TestSplitPath(t *testing.T) {
	cases := []struct {
		path  string
		appID string
		rest  string
		ok    bool
	}{
		{"/apps/app_1/", "app_1", "", true},
		{"/apps/app_1", "app_1", "", true},
		{"/apps/app_1/index.html", "app_1", "index.html", true},
		{"/apps/app_1/assets/a.js", "app_1", "assets/a.js", true},
		{"/apps/", "", "", false},
		{"/apps", "", "", false},
		{"/other/app_1/", "", "", false},
	}
	for _, tc := range cases {
		appID, rest, err := splitPath(tc.path)
		if tc.ok && err != nil {
			t.Fatalf("%s 应通过，实际 %v", tc.path, err)
		}
		if !tc.ok {
			if err == nil {
				t.Fatalf("%s 应报错", tc.path)
			}
			continue
		}
		if appID != tc.appID || rest != tc.rest {
			t.Fatalf("%s → (%q,%q)，期望 (%q,%q)", tc.path, appID, rest, tc.appID, tc.rest)
		}
	}
}

// TestProxyPassThrough 覆盖核心转发：前缀被剥掉，query 保留。
func TestProxyPassThrough(t *testing.T) {
	var gotPath, gotQuery, gotHost, gotPrefix string
	be := backend(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotHost = r.Host
		gotPrefix = r.Header.Get("X-Forwarded-Prefix")
		_, _ = w.Write([]byte("hello-from-app"))
	})

	gw := New(Config{Resolver: &fakeResolver{target: targetOf(t, be)}})
	front := httptest.NewServer(gw)
	defer front.Close()

	resp, err := http.Get(front.URL + "/apps/app_1/assets/a.js?v=2")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("状态码=%d", resp.StatusCode)
	}
	if string(body) != "hello-from-app" {
		t.Fatalf("响应体=%q", body)
	}
	if gotPath != "/assets/a.js" {
		t.Fatalf("后端收到的路径=%q，期望 /assets/a.js", gotPath)
	}
	if gotQuery != "v=2" {
		t.Fatalf("query 丢了: %q", gotQuery)
	}
	if gotHost == "" || strings.Contains(gotHost, "127.0.0.1:") == false {
		t.Fatalf("Host 应改写成容器地址，实际 %q", gotHost)
	}
	if gotPrefix != "/apps/app_1" {
		t.Fatalf("X-Forwarded-Prefix=%q", gotPrefix)
	}
}

// TestRedirectAddsSlash 覆盖 /apps/<id> → /apps/<id>/：
// 少了这个斜杠，页面里的相对路径会解析到 /apps/ 下，资源全 404。
func TestRedirectAddsSlash(t *testing.T) {
	gw := New(Config{Resolver: &fakeResolver{err: ErrNotFound}})
	front := httptest.NewServer(gw)
	defer front.Close()

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Get(front.URL + "/apps/app_1")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently {
		t.Fatalf("状态码=%d，期望 301", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "/apps/app_1/" {
		t.Fatalf("Location=%q", loc)
	}
}

// TestErrors 覆盖错误映射：不存在 404、没运行 503。
func TestErrors(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"不存在", ErrNotFound, http.StatusNotFound, "app_not_found"},
		{"未运行", ErrNotRunning, http.StatusServiceUnavailable, "app_not_running"},
		{"启动中", ErrStarting, http.StatusServiceUnavailable, "app_starting"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gw := New(Config{Resolver: &fakeResolver{err: tc.err}})
			front := httptest.NewServer(gw)
			defer front.Close()

			resp, err := http.Get(front.URL + "/apps/app_x/")
			if err != nil {
				t.Fatalf("请求失败: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("状态码=%d，期望 %d", resp.StatusCode, tc.status)
			}
			var body map[string]string
			_ = json.NewDecoder(resp.Body).Decode(&body)
			if body["code"] != tc.code {
				t.Fatalf("错误码=%q，期望 %q", body["code"], tc.code)
			}
		})
	}
}

// TestCacheAvoidsRepeatedResolve 覆盖缓存：一个页面几十个资源请求，
// 不能每个都去查库 + inspect 容器。
func TestCacheAvoidsRepeatedResolve(t *testing.T) {
	be := backend(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	resolver := &fakeResolver{target: targetOf(t, be)}
	gw := New(Config{Resolver: resolver, CacheTTL: time.Minute})
	front := httptest.NewServer(gw)
	defer front.Close()

	for i := 0; i < 5; i++ {
		resp, err := http.Get(front.URL + "/apps/app_1/x.js")
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		resp.Body.Close()
	}
	if resolver.calls != 1 {
		t.Fatalf("解析次数=%d，期望 1（应命中缓存）", resolver.calls)
	}
}

// TestCacheExpires 覆盖缓存过期后会重新解析（容器重建换了 IP）。
func TestCacheExpires(t *testing.T) {
	be := backend(t, func(w http.ResponseWriter, r *http.Request) {})
	resolver := &fakeResolver{target: targetOf(t, be)}
	gw := New(Config{Resolver: resolver, CacheTTL: 10 * time.Millisecond})
	front := httptest.NewServer(gw)
	defer front.Close()

	get := func() {
		resp, err := http.Get(front.URL + "/apps/app_1/")
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		resp.Body.Close()
	}

	get()
	time.Sleep(20 * time.Millisecond)
	get()
	if resolver.calls != 2 {
		t.Fatalf("解析次数=%d，期望 2（过期后应重新解析）", resolver.calls)
	}
}

// TestUpstreamUnreachableReturns502 覆盖后端挂了的情况。
func TestUpstreamUnreachableReturns502(t *testing.T) {
	gw := New(Config{Resolver: &fakeResolver{
		// 127.0.0.1:1 会立刻 connection refused，不用等超时
		target: Target{IP: "127.0.0.1", Port: 1, Status: "running"},
	}, CacheTTL: time.Minute})
	front := httptest.NewServer(gw)
	defer front.Close()

	resp, err := http.Get(front.URL + "/apps/app_1/")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("状态码=%d，期望 502", resp.StatusCode)
	}
}

// TestNonAppsPathReturns404 覆盖非 /apps/ 前缀。
func TestNonAppsPathReturns404(t *testing.T) {
	gw := New(Config{Resolver: &fakeResolver{}})
	front := httptest.NewServer(gw)
	defer front.Close()

	resp, err := http.Get(front.URL + "/healthz")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("状态码=%d，期望 404", resp.StatusCode)
	}
}

// TestResolveGenericError 覆盖解析过程报错（例如 DB 故障）。
func TestResolveGenericError(t *testing.T) {
	gw := New(Config{Resolver: &fakeResolver{err: errors.New("db down")}})
	front := httptest.NewServer(gw)
	defer front.Close()

	resp, err := http.Get(front.URL + "/apps/app_1/")
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("状态码=%d，期望 502", resp.StatusCode)
	}
}

// TestTouchThrottled 覆盖生命周期顺延的节流：一个页面的几十个资源请求
// 不能每个都写库，但第一次访问必须立刻生效。
func TestTouchThrottled(t *testing.T) {
	be := backend(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) })

	var mu sync.Mutex
	touched := 0
	gw := New(Config{
		Resolver: &fakeResolver{target: targetOf(t, be)},
		Touch: func(ctx context.Context, appID string) {
			mu.Lock()
			touched++
			mu.Unlock()
		},
		// 固定时钟，避免测试依赖真实时间
	})
	now := time.Now()
	gw.now = func() time.Time { return now }

	front := httptest.NewServer(gw)
	defer front.Close()

	get := func() {
		resp, err := http.Get(front.URL + "/apps/app_1/x.js")
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		resp.Body.Close()
	}

	get()
	time.Sleep(50 * time.Millisecond) // 等异步 touch 完成
	mu.Lock()
	first := touched
	mu.Unlock()
	if first != 1 {
		t.Fatalf("首次访问应触发 1 次 touch，实际 %d", first)
	}

	// 同一分钟内再访问若干次：不应再触发。
	get()
	get()
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	second := touched
	mu.Unlock()
	if second != 1 {
		t.Fatalf("60 秒内不应重复 touch，实际 %d 次", second)
	}

	// 时间推进超过节流窗口后，应再次触发。
	now = now.Add(2 * time.Minute)
	get()
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	third := touched
	mu.Unlock()
	if third != 2 {
		t.Fatalf("超过节流窗口后应再次 touch，实际 %d 次", third)
	}
}
