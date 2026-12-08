package app

import (
	"errors"
	"testing"

	"deepapps/internal/build"
	"deepapps/internal/testutil"
)

// TestNetworkName 覆盖每用户网络命名。
//
// 这是安全边界的一部分：网络名拼错会让容器落到不存在的网络上，
// 或者更糟——落到一个共享网络上导致跨账号互通。
func TestNetworkName(t *testing.T) {
	cases := []struct {
		owner uint64
		want  string
	}{
		{42, "dt-u42"},
		{1, "dt-u1"},
		{18446744073709551615, "dt-u18446744073709551615"},
	}
	for _, tc := range cases {
		if got := NetworkName(tc.owner); got != tc.want {
			t.Fatalf("NetworkName(%d)=%q，期望 %q", tc.owner, got, tc.want)
		}
	}
}

// TestParseOwnerNetwork 覆盖反向解析：只认我们自己的网络前缀。
func TestParseOwnerNetwork(t *testing.T) {
	if owner, ok := ParseOwnerNetwork("dt-u42"); !ok || owner != 42 {
		t.Fatalf("解析 dt-u42 失败: %d %v", owner, ok)
	}
	for _, name := range []string{"bridge", "deeptalk_default", "dt-u", "dt-uabc", "dt-42"} {
		if _, ok := ParseOwnerNetwork(name); ok {
			t.Fatalf("%q 不应被识别为用户网络", name)
		}
	}
}

// TestContainerAndVolumeName 覆盖容器名/卷名生成：必须是 Docker 合法名称。
func TestContainerAndVolumeName(t *testing.T) {
	appID := "app_01jgf8z3k4m5n6p7q8r9s0t1vw"
	if got := ContainerName(appID); got != "app-01jgf8z3k4m5n6p7q8r9s0t1vw" {
		t.Fatalf("容器名 = %q", got)
	}
	if got := VolumeName(appID); got != "dta-01jgf8z3k4m5n6p7q8r9s0t1vw" {
		t.Fatalf("卷名 = %q", got)
	}
}

// TestValidateBaseImage 覆盖基础镜像白名单。
//
// 关键用例：`FROM ubuntu` 必须被拒（防用镜像当通用执行环境把磁盘撑满）；
// nginx:alpine 不在 v1 白名单（决策 6：静态统一 busybox，只有一条运行路径）。
func TestValidateBaseImage(t *testing.T) {
	ok := []struct{ kind, image string }{
		{build.KindStatic, ""},                   // 空 = 用默认
		{build.KindStatic, "alpine:3.20"},        // 纯 alpine
		{build.KindNode, "node:22-alpine"},       //
		{build.KindPython, "python:3.12-alpine"}, //
		{build.KindGo, "alpine:3.20"},            // go 的运行镜像是 alpine
	}
	for _, tc := range ok {
		if err := build.ValidateBaseImage(tc.kind, tc.image); err != nil {
			t.Fatalf("kind=%s image=%q 应通过，实际报错: %v", tc.kind, tc.image, err)
		}
	}

	bad := []struct{ kind, image string }{
		{build.KindStatic, "ubuntu:22.04"},   // 不在白名单
		{build.KindStatic, "nginx:alpine"},   // v1 不启用 nginx
		{build.KindStatic, "node:22-alpine"}, // 与 kind 不匹配
		{build.KindNode, "alpine:3.20"},      // node 需要 node 基础镜像
		{build.KindGo, "golang:1.26-alpine"}, // go 的**运行**阶段不能用 golang
		{build.KindStatic, "alpine:latest"},  // 白名单是精确匹配
	}
	for _, tc := range bad {
		if err := build.ValidateBaseImage(tc.kind, tc.image); err == nil {
			t.Fatalf("kind=%s image=%q 应被拒绝", tc.kind, tc.image)
		}
	}
}

// TestValidateCreate 覆盖建应用入参的区间校验与缺省值。
func TestValidateCreate(t *testing.T) {
	cfg := testutil.NewConfig(t)

	t.Run("缺省值被补齐", func(t *testing.T) {
		in := CreateRequest{Name: "demo", Kind: build.KindStatic}
		if err := ValidateCreate(cfg, &in); err != nil {
			t.Fatalf("应通过: %v", err)
		}
		if in.MemoryMB != cfg.Runtime.MemoryMBDefault {
			t.Fatalf("memory_mb 未补默认值: %d", in.MemoryMB)
		}
		if in.CPU != cfg.Runtime.CPUDefault {
			t.Fatalf("cpu 未补默认值: %v", in.CPU)
		}
		if in.Port != cfg.Runtime.PortDefault {
			t.Fatalf("port 未补默认值: %d", in.Port)
		}
		if in.TTLSeconds != cfg.Runtime.TTLSecondsDefault {
			t.Fatalf("ttl 未补默认值: %d", in.TTLSeconds)
		}
	})

	t.Run("ttl=-1 表示永不过期", func(t *testing.T) {
		in := CreateRequest{Name: "demo", Kind: build.KindStatic, TTLSeconds: -1}
		if err := ValidateCreate(cfg, &in); err != nil {
			t.Fatalf("应通过: %v", err)
		}
		if in.TTLSeconds != 0 {
			t.Fatalf("ttl 应变成 0，实际 %d", in.TTLSeconds)
		}
	})

	t.Run("超上限内存被拒", func(t *testing.T) {
		in := CreateRequest{Name: "demo", Kind: build.KindStatic, MemoryMB: cfg.Runtime.MemoryMBMax + 1}
		err := ValidateCreate(cfg, &in)
		if !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("应返回 ErrInvalidArgument，实际 %v", err)
		}
	})

	t.Run("低位端口被拒", func(t *testing.T) {
		in := CreateRequest{Name: "demo", Kind: build.KindStatic, Port: 80}
		if err := ValidateCreate(cfg, &in); err == nil {
			t.Fatal("端口 80 应被拒绝（非 root 绑定不了）")
		}
	})

	t.Run("非法 kind 被拒", func(t *testing.T) {
		in := CreateRequest{Name: "demo", Kind: "wasm"}
		if err := ValidateCreate(cfg, &in); err == nil {
			t.Fatal("未知 kind 应被拒绝")
		}
	})

	t.Run("白名单外镜像返回专用错误", func(t *testing.T) {
		in := CreateRequest{Name: "demo", Kind: build.KindStatic, BaseImage: "ubuntu:22.04"}
		err := ValidateCreate(cfg, &in)
		if !errors.Is(err, ErrBaseImageDenied) {
			t.Fatalf("应返回 ErrBaseImageDenied，实际 %v", err)
		}
	})
}

// TestNormalizeSlug 覆盖 slug 派生：中文名要被折叠，非法字符被清掉。
func TestNormalizeSlug(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Todo List", "todo-list"},
		{"my_app", "my-app"},
		{"  Spaced  out  ", "spaced-out"},
		{"待办清单", ""}, // 纯中文没有可用字符 → 由调用方兜底成随机串
		{"v1.2.3", "v1-2-3"},
	}
	for _, tc := range cases {
		if got := NormalizeSlug(tc.in); got != tc.want {
			t.Fatalf("NormalizeSlug(%q)=%q，期望 %q", tc.in, got, tc.want)
		}
	}
}

// TestValidSlug 覆盖 slug 正则。
func TestValidSlug(t *testing.T) {
	valid := []string{"a", "todo", "todo-list-2", "app0123456789012345678901234567"}
	for _, s := range valid {
		if !ValidSlug(s) {
			t.Fatalf("%q 应合法", s)
		}
	}
	invalid := []string{"", "-todo", "Todo", "a_b", "a b", "a/b", "app012345678901234567890123456789"}
	for _, s := range invalid {
		if ValidSlug(s) {
			t.Fatalf("%q 应非法", s)
		}
	}
}
