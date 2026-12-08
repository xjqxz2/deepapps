package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/docker/docker/api/types/build"
	"github.com/docker/docker/api/types/image"
)

// buildTailMaxBytes 是累积的构建日志尾部上限；业务层会再按配置截断。
const buildTailMaxBytes = 64 << 10

// buildMessage 是 daemon 构建流里的一条 JSON 消息。
// 只解出需要的字段：stream 是正常输出，errorDetail/error 是失败原因，aux 里可能带镜像 ID。
type buildMessage struct {
	Stream      string `json:"stream"`
	Status      string `json:"status"`
	Error       string `json:"error"`
	ErrorDetail *struct {
		Message string `json:"message"`
	} `json:"errorDetail"`
	Aux *struct {
		ID string `json:"ID"`
	} `json:"aux"`
}

// BuildImage 用「内存里的 tar 上下文」构建镜像。
//
// 关键点：**不传宿主机路径**。daemon 可能跑在容器里，路径是宿主机语义，
// 把 /srv/deepapps/data/src/... 交给它是看不到文件的；而把上下文打成 tar 流推过去，
// 无论 daemon 在哪都能工作。
func (e *Engine) BuildImage(ctx context.Context, spec BuildSpec) (*BuildResult, error) {
	if spec.Tag == "" {
		return nil, fmt.Errorf("构建镜像必须指定 tag")
	}
	if strings.TrimSpace(spec.Dockerfile) == "" {
		return nil, fmt.Errorf("Dockerfile 为空")
	}

	// 1) 校验上下文目录。只发 Dockerfile 会让 COPY 拿到空目录，是真实踩过的坑。
	srcInfo, err := os.Stat(spec.ContextDir)
	if err != nil {
		return nil, fmt.Errorf("读取构建上下文 %s: %w", spec.ContextDir, err)
	}
	if !srcInfo.IsDir() {
		return nil, fmt.Errorf("构建上下文不是目录: %s", spec.ContextDir)
	}

	// 2) 组装构建参数。
	args := make(map[string]*string, len(spec.BuildArgs))
	for k, v := range spec.BuildArgs {
		val := v
		args[k] = &val
	}

	opts := build.ImageBuildOptions{
		Dockerfile:  "Dockerfile",
		Tags:        []string{spec.Tag},
		Remove:      true, // 构建用的中间容器用完即删
		ForceRemove: true,
		NetworkMode: spec.NetworkMode,
		BuildArgs:   args,
		// 用 daemon 内建的经典 builder：Dockerfile 完全由我们生成，
		// 不需要 BuildKit 的 session 协议（那需要额外挂类型与守护进程交互）。
		Version: build.BuilderVersion("1"),
	}

	// 用 io.Pipe 边打包边发送：源码最大 40MB，全量放内存没必要，
	// 而且流式发送能让 daemon 一边收一边开始构建。
	pr, pw := io.Pipe()
	go func() {
		_, werr := writeBuildContext(pw, spec.Dockerfile, spec.ContextDir, srcInfo)
		// CloseWithError 会把错误透传给 ImageBuild 的读取端。
		_ = pw.CloseWithError(werr)
	}()
	defer func() { _ = pr.Close() }()

	resp, err := e.cli.ImageBuild(ctx, pr, opts)
	if err != nil {
		return nil, normalize(err)
	}
	defer func() { _ = resp.Body.Close() }()

	// 3) 解析 JSON 流，累积日志尾部、捕获错误与镜像 ID。
	result := &BuildResult{}
	var tail strings.Builder
	var buildErr string

	dec := json.NewDecoder(resp.Body)
	for {
		var msg buildMessage
		if err := dec.Decode(&msg); err != nil {
			if err == io.EOF {
				break
			}
			return nil, fmt.Errorf("解析构建流: %w: %w", err, ErrUnavailable)
		}
		chunk := msg.Stream
		if chunk == "" && msg.Status != "" {
			// status 消息（例如 "Pulling from library/alpine"）也要进日志，否则失败时上下文太少。
			chunk = msg.Status + "\n"
		}
		if chunk != "" {
			appendTail(&tail, chunk)
			if spec.LogSink != nil {
				spec.LogSink(chunk)
			}
		}
		if msg.ErrorDetail != nil && msg.ErrorDetail.Message != "" {
			buildErr = msg.ErrorDetail.Message
		} else if msg.Error != "" {
			buildErr = msg.Error
		}
		if msg.Aux != nil && msg.Aux.ID != "" {
			result.ImageID = msg.Aux.ID
		}
	}

	result.LogTail = tail.String()
	if buildErr != "" {
		return result, fmt.Errorf("镜像构建失败: %s", buildErr)
	}
	return result, nil
}

// appendTail 把 chunk 追加到尾部缓冲，超过上限时只保留后段。
// 之所以在这里也截断：构建输出可能是几十 MB，全量留在内存里没有意义。
func appendTail(b *strings.Builder, chunk string) {
	if b.Len()+len(chunk) <= buildTailMaxBytes {
		b.WriteString(chunk)
		return
	}
	merged := b.String() + chunk
	if len(merged) > buildTailMaxBytes {
		merged = merged[len(merged)-buildTailMaxBytes:]
	}
	b.Reset()
	b.WriteString(merged)
}

// ImageExists 判断镜像是否存在。
func (e *Engine) ImageExists(ctx context.Context, tag string) (bool, error) {
	if tag == "" {
		return false, nil
	}
	_, _, err := e.cli.ImageInspectWithRaw(ctx, tag)
	if err != nil {
		if IsNotFound(normalize(err)) {
			return false, nil
		}
		return false, normalize(err)
	}
	return true, nil
}

// ImageSize 返回镜像大小（字节）。
func (e *Engine) ImageSize(ctx context.Context, tag string) (int64, error) {
	info, _, err := e.cli.ImageInspectWithRaw(ctx, tag)
	if err != nil {
		return 0, normalize(err)
	}
	return info.Size, nil
}

// RemoveImage 删除镜像；不存在视为成功。
// force 会同时移除依赖它的悬空父层，避免反复部署把磁盘撑满。
func (e *Engine) RemoveImage(ctx context.Context, tag string) error {
	if tag == "" {
		return nil
	}
	_, err := e.cli.ImageRemove(ctx, tag, image.RemoveOptions{Force: true, PruneChildren: true})
	if err != nil && IsNotFound(normalize(err)) {
		return nil
	}
	return normalize(err)
}

// buildTimeout 兜底：调用方未指定超时时给一个保守值，防止构建挂死。
func buildTimeout(d time.Duration) time.Duration {
	if d <= 0 {
		return 10 * time.Minute
	}
	return d
}
