package tarload

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// makeTar 构造一个测试用 tar 流。
type entry struct {
	name     string
	body     string
	typeflag byte
	mode     int64
}

func makeTar(t *testing.T, entries []entry) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	tw := tar.NewWriter(buf)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     e.mode,
			Typeflag: e.typeflag,
			Size:     int64(len(e.body)),
		}
		if e.mode == 0 {
			hdr.Mode = 0o644
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("写 tar 头: %v", err)
		}
		if e.typeflag == tar.TypeReg && e.body != "" {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("写 tar 内容: %v", err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("关闭 tar: %v", err)
	}
	return buf
}

// TestUnpackRejectsTraversal 覆盖路径穿越与绝对路径：必须整包拒绝。
func TestUnpackRejectsTraversal(t *testing.T) {
	cases := []struct{ name, entryName string }{
		{"上跳一级", "../evil.txt"},
		{"深上跳", "../../etc/passwd"},
		{"绝对路径", "/etc/cron.d/evil"},
		{"反斜杠上跳", "..\\..\\evil.txt"},
		{"中途上跳", "a/../../evil.txt"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst := t.TempDir()
			buf := makeTar(t, []entry{{name: tc.entryName, body: "x", typeflag: tar.TypeReg}})
			_, err := Unpack(context.Background(), buf, dst, Limits{MaxBytes: 1 << 20, MaxFiles: 10})
			if !errors.Is(err, ErrUnsafePath) {
				t.Fatalf("应返回 ErrUnsafePath，实际 %v", err)
			}
		})
	}
}

// TestUnpackDropsLinks 覆盖符号链接/硬链接/设备文件被丢弃（不报错）。
func TestUnpackDropsLinks(t *testing.T) {
	dst := t.TempDir()
	buf := makeTar(t, []entry{
		{name: "ok.txt", body: "hello", typeflag: tar.TypeReg},
		{name: "link", typeflag: tar.TypeSymlink},
		{name: "hard", typeflag: tar.TypeLink},
		{name: "fifo", typeflag: tar.TypeFifo},
	})

	res, err := Unpack(context.Background(), buf, dst, Limits{MaxBytes: 1 << 20, MaxFiles: 10})
	if err != nil {
		t.Fatalf("解包失败: %v", err)
	}
	if res.FileCount != 1 || !res.HasFile("ok.txt") {
		t.Fatalf("应只写入 ok.txt，实际 %+v", res)
	}
	if res.Skipped != 3 {
		t.Fatalf("应丢弃 3 个条目，实际 %d", res.Skipped)
	}
	if _, err := os.Stat(filepath.Join(dst, "link")); !os.IsNotExist(err) {
		t.Fatal("符号链接不应被创建")
	}
}

// TestUnpackLimits 覆盖体积与条目数上限。
func TestUnpackLimits(t *testing.T) {
	t.Run("单文件超限", func(t *testing.T) {
		dst := t.TempDir()
		buf := makeTar(t, []entry{{name: "big.bin", body: "0123456789", typeflag: tar.TypeReg}})
		_, err := Unpack(context.Background(), buf, dst, Limits{MaxBytes: 1 << 20, MaxFileBytes: 5, MaxFiles: 10})
		if !errors.Is(err, ErrTooLarge) {
			t.Fatalf("应返回 ErrTooLarge，实际 %v", err)
		}
	})

	t.Run("总量超限", func(t *testing.T) {
		dst := t.TempDir()
		buf := makeTar(t, []entry{
			{name: "a.txt", body: "0123456789", typeflag: tar.TypeReg},
			{name: "b.txt", body: "0123456789", typeflag: tar.TypeReg},
		})
		_, err := Unpack(context.Background(), buf, dst, Limits{MaxBytes: 15, MaxFiles: 10})
		if !errors.Is(err, ErrTooLarge) {
			t.Fatalf("应返回 ErrTooLarge，实际 %v", err)
		}
	})

	t.Run("条目数超限", func(t *testing.T) {
		dst := t.TempDir()
		var entries []entry
		for i := 0; i < 5; i++ {
			entries = append(entries, entry{name: "f" + string(rune('a'+i)) + ".txt", body: "x", typeflag: tar.TypeReg})
		}
		buf := makeTar(t, entries)
		_, err := Unpack(context.Background(), buf, dst, Limits{MaxBytes: 1 << 20, MaxFiles: 2})
		if !errors.Is(err, ErrTooManyFiles) {
			t.Fatalf("应返回 ErrTooManyFiles，实际 %v", err)
		}
	})

	t.Run("空 tar", func(t *testing.T) {
		dst := t.TempDir()
		buf := makeTar(t, nil)
		_, err := Unpack(context.Background(), buf, dst, Limits{MaxBytes: 1 << 20, MaxFiles: 10})
		if !errors.Is(err, ErrEmpty) {
			t.Fatalf("应返回 ErrEmpty，实际 %v", err)
		}
	})
}

// TestUnpackPreservesExecBit 覆盖权限归一：有执行位保留 0755，否则 0644。
func TestUnpackPreservesExecBit(t *testing.T) {
	dst := t.TempDir()
	buf := makeTar(t, []entry{
		{name: "run.sh", body: "#!/bin/sh\n", typeflag: tar.TypeReg, mode: 0o755},
		{name: "readme.md", body: "hi", typeflag: tar.TypeReg, mode: 0o644},
		{name: "weird.bin", body: "x", typeflag: tar.TypeReg, mode: 0o600},
	})
	if _, err := Unpack(context.Background(), buf, dst, Limits{MaxBytes: 1 << 20, MaxFiles: 10}); err != nil {
		t.Fatalf("解包失败: %v", err)
	}
	if info, _ := os.Stat(filepath.Join(dst, "run.sh")); info.Mode().Perm() != 0o755 {
		t.Fatalf("run.sh 权限=%v，期望 0755", info.Mode().Perm())
	}
	if info, _ := os.Stat(filepath.Join(dst, "weird.bin")); info.Mode().Perm() != 0o644 {
		t.Fatalf("weird.bin 权限=%v，期望被归一为 0644", info.Mode().Perm())
	}
}

// TestUnpackNestedDirs 覆盖嵌套目录结构被正确保留。
func TestUnpackNestedDirs(t *testing.T) {
	dst := t.TempDir()
	buf := makeTar(t, []entry{
		{name: "index.html", body: "<html>", typeflag: tar.TypeReg},
		{name: "assets/app.js", body: "console.log(1)", typeflag: tar.TypeReg},
		{name: "assets/css", typeflag: tar.TypeDir, mode: 0o755},
	})
	res, err := Unpack(context.Background(), buf, dst, Limits{MaxBytes: 1 << 20, MaxFiles: 10})
	if err != nil {
		t.Fatalf("解包失败: %v", err)
	}
	if !res.HasFile("assets/app.js") {
		t.Fatalf("嵌套文件缺失: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(dst, "assets", "app.js")); err != nil {
		t.Fatalf("嵌套文件未落盘: %v", err)
	}
}

// TestSafeRel 直接覆盖路径校验纯函数。
func TestSafeRel(t *testing.T) {
	okCases := map[string]string{
		"index.html": "index.html",
		"a/b/c.txt":  "a/b/c.txt",
		"./x.txt":    "x.txt",
		"a//b.txt":   "a/b.txt",
	}
	for in, want := range okCases {
		got, ok := SafeRel(in)
		if !ok || got != want {
			t.Fatalf("SafeRel(%q)=%q,%v，期望 %q", in, got, ok, want)
		}
	}

	badCases := []string{"", "../x", "/x", "a/../../x", "C:/x", "a\x00b"}
	for _, in := range badCases {
		if _, ok := SafeRel(in); ok {
			t.Fatalf("SafeRel(%q) 应拒绝", in)
		}
	}
}
