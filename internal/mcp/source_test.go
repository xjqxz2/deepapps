package mcp

import (
	"archive/tar"
	"bytes"
	"io"
	"strings"
	"testing"
)

// TestBuildSourceTar 覆盖正常打包：路径、内容、可执行位。
func TestBuildSourceTar(t *testing.T) {
	data, err := BuildSourceTar([]SourceFile{
		{Path: "index.html", Content: "<h1>hi</h1>"},
		{Path: "assets/app.js", Content: "console.log(1)"},
		{Path: "run.sh", Content: "#!/bin/sh\n", Executable: true},
	})
	if err != nil {
		t.Fatalf("打包失败: %v", err)
	}

	got := map[string]struct {
		body string
		mode int64
	}{}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("解析 tar: %v", err)
		}
		body, _ := io.ReadAll(tr)
		got[hdr.Name] = struct {
			body string
			mode int64
		}{string(body), hdr.Mode}
	}

	if len(got) != 3 {
		t.Fatalf("条目数=%d，期望 3", len(got))
	}
	if got["index.html"].body != "<h1>hi</h1>" {
		t.Fatalf("index.html 内容不对: %q", got["index.html"].body)
	}
	if got["assets/app.js"].mode != 0o644 {
		t.Fatalf("普通文件权限=%o，期望 0644", got["assets/app.js"].mode)
	}
	if got["run.sh"].mode != 0o755 {
		t.Fatalf("可执行文件权限=%o，期望 0755", got["run.sh"].mode)
	}
}

// TestBuildSourceTarRejectsBadPaths 覆盖路径校验：模型很容易写出这些形式，必须挡住。
func TestBuildSourceTarRejectsBadPaths(t *testing.T) {
	cases := []struct {
		name string
		path string
	}{
		{"绝对路径", "/etc/passwd"},
		{"上级穿越", "../evil.txt"},
		{"山级穿越", "a/../../evil.txt"},
		{"反斜杠穿越", `..\..\evil.txt`},
		{"盘符", "C:/evil.txt"},
		{"空路径", ""},
		{"非规范路径", "./index.html"},
		{"重复斜杠", "a//b.txt"},
		{"当前目录", "."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BuildSourceTar([]SourceFile{{Path: tc.path, Content: "x"}})
			if err == nil {
				t.Fatalf("路径 %q 应被拒绝", tc.path)
			}
		})
	}
}

// TestBuildSourceTarRejectsDuplicates 覆盖重复路径。
func TestBuildSourceTarRejectsDuplicates(t *testing.T) {
	_, err := BuildSourceTar([]SourceFile{
		{Path: "a.txt", Content: "1"},
		{Path: "a.txt", Content: "2"},
	})
	if err == nil || !strings.Contains(err.Error(), "重复") {
		t.Fatalf("重复路径应报错，实际 %v", err)
	}
}

// TestBuildSourceTarRejectsEmpty 覆盖空文件列表。
func TestBuildSourceTarRejectsEmpty(t *testing.T) {
	if _, err := BuildSourceTar(nil); err == nil {
		t.Fatal("空 files 应报错")
	}
}

// TestBuildSourceTarSizeLimit 覆盖总量上限。
func TestBuildSourceTarSizeLimit(t *testing.T) {
	big := strings.Repeat("a", 1<<20) // 1MB
	files := make([]SourceFile, 0, 41)
	for i := 0; i < 41; i++ {
		files = append(files, SourceFile{Path: "f" + string(rune('a'+i%26)) + string(rune('0'+i/26)) + ".txt", Content: big})
	}
	if _, err := BuildSourceTar(files); err == nil {
		t.Fatal("超过 40MB 应报错")
	}
}

// TestSafePath 直接覆盖路径规范化函数。
func TestSafePath(t *testing.T) {
	ok := map[string]string{
		"index.html": "index.html",
		"a/b/c.txt":  "a/b/c.txt",
		"说明.md":      "说明.md",
	}
	for in, want := range ok {
		got, err := safePath(in)
		if err != nil || got != want {
			t.Fatalf("safePath(%q)=%q,%v，期望 %q", in, got, err, want)
		}
	}
}
