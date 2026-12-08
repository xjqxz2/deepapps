package mcp

import (
	"archive/tar"
	"bytes"
	"fmt"
	"path"
	"sort"
	"strings"
)

// 与 control plane 侧一致的上限。这里再挡一次是为了给出**清晰的错误信息**：
// 让模型知道是「文件太大」而不是去猜服务端为什么 413。
const (
	maxSourceBytes = 40 << 20 // 40MB，与 build.source_max_bytes 默认值一致
	maxSourceFiles = 5000     // 与 build.unpack_max_files 一致
)

// SourceFile 是一个待打包的文件。
type SourceFile struct {
	Path       string `json:"path" jsonschema:"相对于应用根目录的路径，例如 index.html 或 assets/app.js；不允许绝对路径或 .."`
	Content    string `json:"content" jsonschema:"文件内容（UTF-8 文本）"`
	Executable bool   `json:"executable,omitempty" jsonschema:"可选：是否需要可执行位（脚本类文件）"`
}

// BuildSourceTar 把文件列表打成 tar 流，返回字节流。
//
// 为什么让 MCP 侧负责打包：模型直接产出「文件 + 内容」最自然，
// 让它自己算 tar 头、权限位、校验和只会增加出错面。
//
// 校验规则与服务端 tarload 保持一致（这里先挡一次，服务端还会再挡一次）：
// 拒绝绝对路径、`..`、反斜杠穿越、空路径、盘符形式。
func BuildSourceTar(files []SourceFile) ([]byte, error) {
	if len(files) == 0 {
		return nil, fmt.Errorf("files 不能为空：至少要有 index.html（static）或 package.json（node）等必需文件")
	}
	if len(files) > maxSourceFiles {
		return nil, fmt.Errorf("文件数 %d 超过上限 %d", len(files), maxSourceFiles)
	}

	// 排序保证同样输入产出同样字节（便于排查与断言）。
	ordered := make([]SourceFile, len(files))
	copy(ordered, files)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Path < ordered[j].Path })

	seen := make(map[string]bool, len(ordered))
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	var total int64

	for _, f := range ordered {
		name, err := safePath(f.Path)
		if err != nil {
			return nil, err
		}
		if seen[name] {
			return nil, fmt.Errorf("重复的文件路径 %q", name)
		}
		seen[name] = true

		body := []byte(f.Content)
		total += int64(len(body))
		if total > maxSourceBytes {
			return nil, fmt.Errorf("源码总大小超过上限 %d 字节（40MB）", maxSourceBytes)
		}

		mode := int64(0o644)
		if f.Executable {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{
			Name: name,
			Mode: mode,
			Size: int64(len(body)),
		}); err != nil {
			return nil, fmt.Errorf("写条目 %s: %w", name, err)
		}
		if _, err := tw.Write(body); err != nil {
			return nil, fmt.Errorf("写入 %s: %w", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("关闭 tar: %w", err)
	}
	return buf.Bytes(), nil
}

// safePath 校验并规范化文件路径。
func safePath(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("文件路径不能为空")
	}
	// 反斜杠一律当分隔符看，避免 Windows 风格路径绕过后续检查。
	normalized := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(normalized, "/") {
		return "", fmt.Errorf("不允许绝对路径：%q", raw)
	}
	if len(normalized) >= 2 && normalized[1] == ':' {
		return "", fmt.Errorf("不允许盘符路径：%q", raw)
	}
	clean := path.Clean(normalized)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("路径不允许穿越到上级目录：%q", raw)
	}
	if clean != normalized {
		// 形如 a//b、./a、a/../b 的写法统一拒绝：
		// 模型很容易写出这类路径，而它们会让「服务端看到的路径」与「模型以为的路径」不一致。
		return "", fmt.Errorf("路径需要是规范形式（不要含 ./、//、..）：%q", raw)
	}
	return clean, nil
}
