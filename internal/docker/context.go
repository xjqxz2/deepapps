package docker

import (
	"archive/tar"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// 构建上下文的硬上限。源码本身已在 HTTP 层限到 40MB，
// 这里再兜一层，防止「先生成再发送」的过程中把内存/带宽打爆。
const maxContextBytes = 128 << 20

// 需要跳过、不进入构建上下文的目录。
// `.git` 没必要进镜像；其余情况保持「源码原样」语义，不做隐式排除。
var skipDirs = map[string]bool{
	".git": true,
}

// writeBuildContext 把「生成的 Dockerfile + 应用源码目录」打成 tar 流写进 w。
//
// 为什么必须流式打包：daemon 可能在容器里运行，宿主机路径对它没有意义。
// 只有把内容推过去，`COPY . /app` 才能拿到真实的源码。
//
// 同时写入一个 .dockerignore（排除 Dockerfile 自身），避免生成物被打进 /app。
func writeBuildContext(w io.Writer, dockerfile string, contextDir string, srcInfo os.FileInfo) (int64, error) {
	tw := tar.NewWriter(w)
	var written int64

	// 1) 生成的 Dockerfile
	body := []byte(dockerfile)
	if err := tw.WriteHeader(&tar.Header{
		Name: "Dockerfile",
		Mode: 0o644,
		Size: int64(len(body)),
	}); err != nil {
		return written, fmt.Errorf("写 Dockerfile 头: %w", err)
	}
	if _, err := tw.Write(body); err != nil {
		return written, fmt.Errorf("写 Dockerfile 内容: %w", err)
	}
	written += int64(len(body))

	// 2) .dockerignore：把构建产物本身排除在镜像之外
	ignore := []byte("Dockerfile\n.dockerignore\n")
	if err := tw.WriteHeader(&tar.Header{
		Name: ".dockerignore",
		Mode: 0o644,
		Size: int64(len(ignore)),
	}); err != nil {
		return written, fmt.Errorf("写 .dockerignore 头: %w", err)
	}
	if _, err := tw.Write(ignore); err != nil {
		return written, fmt.Errorf("写 .dockerignore 内容: %w", err)
	}
	written += int64(len(ignore))

	// 3) 源码目录：递归遍历
	if srcInfo == nil || !srcInfo.IsDir() {
		return written, fmt.Errorf("源码目录不存在或不是目录: %s", contextDir)
	}

	err := filepath.Walk(contextDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if skipDirs[info.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		// 符号链接不进上下文：源码解包阶段已经丢弃过链接，这里再防一次。
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}

		rel, err := filepath.Rel(contextDir, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		// 根目录下的 Dockerfile / .dockerignore 用生成版本，跳过源里的同名文件。
		if name == "Dockerfile" || name == ".dockerignore" {
			return nil
		}

		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: info.Size(),
		}
		// 保留可执行位：脚本类产物需要它。
		if info.Mode().Perm()&0o111 != 0 {
			hdr.Mode = 0o755
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("写条目 %s: %w", name, err)
		}
		f, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("打开 %s: %w", name, err)
		}
		n, copyErr := io.Copy(tw, io.LimitReader(f, info.Size()))
		closeErr := f.Close()
		if copyErr != nil {
			return fmt.Errorf("写入 %s: %w", name, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("关闭 %s: %w", name, closeErr)
		}
		written += n
		if written > maxContextBytes {
			return fmt.Errorf("构建上下文超过上限 %d 字节", maxContextBytes)
		}
		return nil
	})
	if err != nil {
		return written, err
	}
	if err := tw.Close(); err != nil {
		return written, fmt.Errorf("关闭上下文: %w", err)
	}
	return written, nil
}

// sanitizeContextName 把路径规范成 tar 内的斜杠相对路径（防御性清洗）。
func sanitizeContextName(name string) string {
	name = filepath.ToSlash(name)
	name = strings.TrimPrefix(name, "./")
	return name
}
