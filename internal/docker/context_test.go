package docker

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// TestWriteBuildContext 覆盖构建上下文打包。
//
// 这是为了钉住一个真实事故：如果只把 Dockerfile 发给 daemon，
// `COPY . /app` 拿到的是空目录，镜像里只剩 Dockerfile，
// 容器能起来、健康检查也能过（404 < 500），但访问任何页面都是 404。
func TestWriteBuildContext(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<h1>hi</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "app.js"), []byte("console.log(1)"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 可执行位要保留
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 源里的 Dockerfile 应被生成的版本覆盖（跳过）
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM ubuntu:22.04"), 0o644); err != nil {
		t.Fatal(err)
	}
	// .git 目录不应进上下文
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	written, err := writeBuildContext(&buf, "FROM alpine:3.20\nCMD [\"httpd\"]\n", dir, info)
	if err != nil {
		t.Fatalf("打包失败: %v", err)
	}
	if written <= 0 {
		t.Fatal("写入字节数应大于 0")
	}

	entries := readTar(t, buf.Bytes())
	if _, ok := entries["index.html"]; !ok {
		t.Fatalf("上下文缺少 index.html（这正是 COPY 拿到空目录的那个 bug）：%v", keys(entries))
	}
	if _, ok := entries["assets/app.js"]; !ok {
		t.Fatalf("上下文缺少嵌套文件：%v", keys(entries))
	}
	if body := entries["Dockerfile"]; body == nil || bytes.Contains(body, []byte("ubuntu")) {
		t.Fatal("Dockerfile 必须是生成版本，不能是源码里的那份")
	}
	if _, ok := entries[".dockerignore"]; !ok {
		t.Fatal("应写入 .dockerignore（排除构建产物）")
	}
	if _, ok := entries[".git/config"]; ok {
		t.Fatal(".git 不应进入构建上下文")
	}
	if mode := entries["run.sh"]; mode == nil {
		t.Fatal("缺少 run.sh")
	}

	// 再解一次，校验可执行位被保留
	tr := tar.NewReader(bytes.NewReader(buf.Bytes()))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Name == "run.sh" && hdr.Mode&0o111 == 0 {
			t.Fatalf("run.sh 的可执行位丢失，mode=%o", hdr.Mode)
		}
	}
}

// TestWriteBuildContextRejectsMissingDir 覆盖上下文目录不存在。
func TestWriteBuildContextRejectsMissingDir(t *testing.T) {
	var buf bytes.Buffer
	if _, err := writeBuildContext(&buf, "FROM alpine\n", "/no/such/dir", nil); err == nil {
		t.Fatal("目录不存在应报错")
	}
}

// readTar 把 tar 内容读成 name -> body 的映射。
func readTar(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("解析 tar: %v", err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("读取 %s: %v", hdr.Name, err)
		}
		out[hdr.Name] = body
	}
	return out
}

// keys 返回映射的键（错误信息用）。
func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
