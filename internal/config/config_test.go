package config

import "testing"

// TestProdRequiresLoopbackAddr 覆盖生产监听地址校验。
//
// 这是为了钉住一次真实事故：配置改动后 prod 回退到 app.yaml 的默认值
// 0.0.0.0:9823，把持有 docker.sock 的控制面暴露到了内网。
func TestProdRequiresLoopbackAddr(t *testing.T) {
	cases := []struct {
		name string
		env  string
		addr string
		mcp  string
		ok   bool
	}{
		{"prod 回环", "prod", "127.0.0.1:9823", "127.0.0.1:9824", true},
		{"prod 全部网卡", "prod", "0.0.0.0:9823", "127.0.0.1:9824", false},
		{"prod 空 host", "prod", ":9823", "127.0.0.1:9824", false},
		{"prod IPv6 回环", "prod", "[::1]:9823", "[::1]:9824", true},
		{"prod MCP 对外", "prod", "127.0.0.1:9823", "0.0.0.0:9824", false},
		{"prod 私有网段（容器互调）", "prod", "172.17.0.1:9823", "172.17.0.1:9824", true},
		{"prod 公网地址", "prod", "8.8.8.8:9823", "172.17.0.1:9824", false},
		{"dev 允许对外", "dev", "0.0.0.0:9823", "0.0.0.0:9824", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			cfg.App.APIKey = "0123456789abcdef0123456789abcdef"
			cfg.App.Env = tc.env
			cfg.App.Addr = tc.addr
			cfg.MCP.Enabled = true
			cfg.MCP.Listen = tc.mcp

			err := cfg.Validate()
			if tc.ok && err != nil {
				t.Fatalf("应通过，实际报错: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("应被拒绝，实际通过")
			}
		})
	}
}

// TestIsSafeBindAddr 直接覆盖「可绑定地址」判定。
func TestIsSafeBindAddr(t *testing.T) {
	safe := []string{"127.0.0.1:9823", "[::1]:9824", "localhost:9823", "172.17.0.1:9823", "10.0.0.5:9823", "192.168.1.2:9823"}
	unsafe := []string{"0.0.0.0:9823", ":9823", "[::]:9823", "8.8.8.8:9823", "", "127.0.0.1"}

	for _, addr := range safe {
		if !isSafeBindAddr(addr) {
			t.Fatalf("%q 应判为可绑定", addr)
		}
	}
	for _, addr := range unsafe {
		if isSafeBindAddr(addr) {
			t.Fatalf("%q 不应判为可绑定", addr)
		}
	}
}

// TestIsLoopbackAddr 直接覆盖地址判定。
func TestIsLoopbackAddr(t *testing.T) {
	loopback := []string{"127.0.0.1:9823", "[::1]:9824", "localhost:9823"}
	notLoopback := []string{"0.0.0.0:9823", ":9823", "10.0.4.16:9823", "", "127.0.0.1"}

	for _, addr := range loopback {
		if !isLoopbackAddr(addr) {
			t.Fatalf("%q 应判为回环", addr)
		}
	}
	for _, addr := range notLoopback {
		if isLoopbackAddr(addr) {
			t.Fatalf("%q 不应判为回环", addr)
		}
	}
}
