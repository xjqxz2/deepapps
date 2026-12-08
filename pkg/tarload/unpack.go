// Package tarload 负责把上传的 tar 流安全地解包到源码目录。
//
// 这是整个系统里最直接面向「不可信输入」的一段代码：deeptalk 被攻破、或者 AI 生成的
// 产物里带了恶意路径，都会打到这里。因此校验与解包写在一起，且校验函数单独导出便于单测。
package tarload

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// 解包相关的哨兵错误，供上层映射成 HTTP 错误码。
var (
	// ErrUnsafePath 表示 tar 里出现了绝对路径、`..` 或非法字符。
	ErrUnsafePath = errors.New("tar: unsafe path")
	// ErrTooLarge 表示超过体积上限（单文件或总量）。
	ErrTooLarge = errors.New("tar: too large")
	// ErrTooManyFiles 表示条目数超过上限。
	ErrTooManyFiles = errors.New("tar: too many files")
	// ErrEmpty 表示 tar 里没有任何文件。
	ErrEmpty = errors.New("tar: no regular file")
)

// Limits 是解包上限，全部来自配置，不允许调用方覆盖。
type Limits struct {
	MaxBytes     int64 // 解包后的总字节上限
	MaxFileBytes int64 // 单个文件的字节上限
	MaxFiles     int   // 普通文件数量上限
}

// Result 是一次解包的结果。
type Result struct {
	Files     []string // 实际写入的相对路径（斜杠分隔），用于校验必需文件
	Bytes     int64    // 解包后的总字节数
	FileCount int      // 普通文件数量
	Skipped   int      // 被丢弃的条目数（符号链接、设备文件等）
}

// Unpack 把 tar 流解包到 dst 目录。
//
// 规则（与 SPEC 7.2 一致）：
//   - 只接受普通文件与目录；符号链接、硬链接、设备/管道/socket 一律丢弃；
//   - 拒绝绝对路径、含 `..` 的路径、带盘符的路径；
//   - 权限归一：带执行位保留 0755，其余 0644；
//   - 超过任一体积/数量上限立即失败（不写出半成品，由调用方删临时目录）。
//
// 返回值中的 Files 是相对路径，调用方用它判断 kind 必需文件是否齐全。
func Unpack(ctx context.Context, r io.Reader, dst string, lim Limits) (Result, error) {
	var res Result
	if dst == "" {
		return res, fmt.Errorf("解包目标目录为空")
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return res, fmt.Errorf("创建目标目录: %w", err)
	}

	absDst, err := filepath.Abs(dst)
	if err != nil {
		return res, fmt.Errorf("解析目标目录: %w", err)
	}

	tr := tar.NewReader(r)
	for {
		// 每处理一个条目检查一次取消，避免超大 tar 拖住请求。
		if err := ctx.Err(); err != nil {
			return res, err
		}

		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return res, fmt.Errorf("读取 tar: %w", err)
		}

		// 目录条目：安全就建，不安全就整包拒绝（目录穿越同样危险）。
		if hdr.Typeflag == tar.TypeDir {
			rel, ok := SafeRel(hdr.Name)
			if !ok {
				return res, fmt.Errorf("%w: %q", ErrUnsafePath, hdr.Name)
			}
			if rel == "." {
				continue
			}
			if err := os.MkdirAll(filepath.Join(absDst, filepath.FromSlash(rel)), 0o755); err != nil {
				return res, fmt.Errorf("创建目录 %s: %w", rel, err)
			}
			continue
		}

		// 只处理普通文件；其余类型静默丢弃（记数，便于排障）。
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			res.Skipped++
			continue
		}

		rel, ok := SafeRel(hdr.Name)
		if !ok {
			return res, fmt.Errorf("%w: %q", ErrUnsafePath, hdr.Name)
		}
		if rel == "." || rel == "" {
			res.Skipped++
			continue
		}
		if lim.MaxFiles > 0 && res.FileCount >= lim.MaxFiles {
			return res, fmt.Errorf("%w: 超过 %d 个文件", ErrTooManyFiles, lim.MaxFiles)
		}
		if lim.MaxFileBytes > 0 && hdr.Size > lim.MaxFileBytes {
			return res, fmt.Errorf("%w: 单文件 %s 超过 %d 字节", ErrTooLarge, rel, lim.MaxFileBytes)
		}
		if lim.MaxBytes > 0 && res.Bytes+hdr.Size > lim.MaxBytes {
			return res, fmt.Errorf("%w: 解包总量超过 %d 字节", ErrTooLarge, lim.MaxBytes)
		}

		target := filepath.Join(absDst, filepath.FromSlash(rel))
		// 双保险：Join 之后必须仍在目标目录内（防符号链接/大小写/盘符等绕过）。
		if !within(absDst, target) {
			return res, fmt.Errorf("%w: %q 解析后逃出目标目录", ErrUnsafePath, hdr.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return res, fmt.Errorf("创建父目录 %s: %w", rel, err)
		}

		mode := os.FileMode(0o644)
		if hdr.Mode&0o111 != 0 {
			mode = 0o755
		}
		// 用 O_EXCL 之外的方式覆盖写：同一个 tar 里重复条目取最后一个（与 tar 语义一致）。
		f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			return res, fmt.Errorf("写入 %s: %w", rel, err)
		}
		// 按 header 声明的剩余字节数拷贝，防止 tar 里塞了超出 header 的数据。
		n, copyErr := io.Copy(f, io.LimitReader(tr, hdr.Size))
		closeErr := f.Close()
		if copyErr != nil {
			return res, fmt.Errorf("写入 %s: %w", rel, copyErr)
		}
		if closeErr != nil {
			return res, fmt.Errorf("关闭 %s: %w", rel, closeErr)
		}
		// 复权：umask 可能把 0755 变成 0700，显式再设一次。
		if err := os.Chmod(target, mode); err != nil {
			return res, fmt.Errorf("设置权限 %s: %w", rel, err)
		}

		res.Bytes += n
		res.FileCount++
		res.Files = append(res.Files, rel)
	}

	if res.FileCount == 0 {
		return res, ErrEmpty
	}
	return res, nil
}

// SafeRel 校验并规范化 tar 内的路径，返回斜杠分隔的相对路径。
// 第二个返回值为 false 表示该路径不安全，调用方必须整包拒绝。
//
// 拒绝清单：空路径、绝对路径、含 `..` 的路径、含 NUL、带 Windows 盘符的路径。
func SafeRel(name string) (string, bool) {
	if name == "" || strings.ContainsRune(name, 0) {
		return "", false
	}
	// tar 规范用 / 分隔；先把反斜杠也当分隔符，避免 Windows 风格路径绕过。
	normalized := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(normalized, "/") {
		return "", false
	}
	// 盘符形式（C:/ 或 C:）在 Linux 上会变成一个普通文件名，但对后续处理仍是隐患。
	if len(normalized) >= 2 && normalized[1] == ':' {
		return "", false
	}
	clean := path.Clean(normalized)
	if clean == "." {
		return ".", true
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	if strings.HasPrefix(clean, "/") {
		return "", false
	}
	return clean, true
}

// within 判断 target 是否在 root 之内。
func within(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// HasFile 判断解包结果里是否包含指定相对路径。
func (r Result) HasFile(name string) bool {
	for _, f := range r.Files {
		if f == name {
			return true
		}
	}
	return false
}
