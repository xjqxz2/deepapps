package build

import (
	"strings"
	"testing"
)

// TestGenerateDockerfile 覆盖四种 kind 的模板关键点。
//
// 断言的是**安全与运行语义**，不是逐字匹配：
//   - 必须 FROM 白名单镜像；
//   - 必须 USER 非 root；
//   - 必须 EXPOSE 正确端口；
//   - static 必须用 busybox httpd（而不是 nginx）。
func TestGenerateDockerfile(t *testing.T) {
	cases := []struct {
		kind     string
		port     int
		contains []string
		notWant  []string
	}{
		{
			kind: KindStatic,
			port: 8080,
			contains: []string{
				"FROM alpine:3.20",
				"USER 65532:65532",
				"EXPOSE 8080",
				"busybox-extras", // Alpine 把 httpd 拆到了这个包里
				`CMD ["httpd","-f","-p","8080","-h","/app"]`,
			},
			notWant: []string{"nginx", "root", "FROM ubuntu"},
		},
		{
			kind: KindNode,
			port: 3000,
			contains: []string{
				"FROM node:22-alpine",
				"USER 1000:1000",
				"EXPOSE 3000",
				"ENV NODE_ENV=production PORT=3000",
			},
			notWant: []string{"FROM ubuntu"},
		},
		{
			kind: KindPython,
			port: 8000,
			contains: []string{
				"FROM python:3.12-alpine",
				"USER 65532:65532",
				"EXPOSE 8000",
			},
		},
		{
			kind: KindGo,
			port: 9000,
			contains: []string{
				"FROM golang:1.26-alpine AS build",
				"FROM alpine:3.20",
				"CGO_ENABLED=0",
				"USER 65532:65532",
				"EXPOSE 9000",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			out, err := GenerateDockerfile(DockerfileOptions{Kind: tc.kind, Port: tc.port, GoProxy: "https://goproxy.cn,direct"})
			if err != nil {
				t.Fatalf("生成失败: %v", err)
			}
			for _, want := range tc.contains {
				if !strings.Contains(out, want) {
					t.Fatalf("模板缺少 %q\n---\n%s", want, out)
				}
			}
			for _, bad := range tc.notWant {
				if strings.Contains(out, bad) {
					t.Fatalf("模板不应包含 %q\n---\n%s", bad, out)
				}
			}
		})
	}
}

// TestGenerateDockerfileRejectsBadInput 覆盖非法入参。
func TestGenerateDockerfileRejectsBadInput(t *testing.T) {
	if _, err := GenerateDockerfile(DockerfileOptions{Kind: "ruby", Port: 8080}); err == nil {
		t.Fatal("未知 kind 应报错")
	}
	if _, err := GenerateDockerfile(DockerfileOptions{Kind: KindStatic, Port: 0}); err == nil {
		t.Fatal("端口为 0 应报错")
	}
}

// TestImageTag 覆盖镜像命名：必须是小写、可被 Docker 接受。
func TestImageTag(t *testing.T) {
	appID := "app_01jgf8z3k4m5n6p7q8r9s0t1vw"
	got := ImageTag(appID, 3)
	want := "deepapps/app_01jgf8z3k4m5n6p7q8r9s0t1vw:r3"
	if got != want {
		t.Fatalf("ImageTag=%q，期望 %q", got, want)
	}
	if got != strings.ToLower(got) {
		t.Fatalf("镜像名必须小写: %q", got)
	}
}

// TestRequiredFiles 覆盖各 kind 的必需文件。
func TestRequiredFiles(t *testing.T) {
	cases := map[string][]string{
		KindStatic: {"index.html"},
		KindNode:   {"package.json"},
		KindPython: {"requirements.txt", "app.py"},
		KindGo:     {"go.mod"},
		"unknown":  nil,
	}
	for kind, want := range cases {
		got := RequiredFiles(kind)
		if len(got) != len(want) {
			t.Fatalf("%s 必需文件=%v，期望 %v", kind, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s 必需文件=%v，期望 %v", kind, got, want)
			}
		}
	}
}

// TestValidKind 覆盖 kind 枚举。
func TestValidKind(t *testing.T) {
	for _, k := range []string{KindStatic, KindNode, KindPython, KindGo} {
		if !ValidKind(k) {
			t.Fatalf("%q 应合法", k)
		}
	}
	for _, k := range []string{"", "ruby", "Static", "go1"} {
		if ValidKind(k) {
			t.Fatalf("%q 应非法", k)
		}
	}
}
