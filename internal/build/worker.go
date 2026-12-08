package build

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"deepapps/internal/config"
	"deepapps/internal/docker"
	"deepapps/internal/event"
	"deepapps/internal/model"
)

// process 执行一次构建任务。
//
// 步骤：抢占版本 → 发 build.started → 生成 Dockerfile → 调 daemon 构建 →
// 写结果 → 发 build.succeeded/failed → （成功时）交给 app 起容器。
func (s *Service) process(ctx context.Context, job Job) {
	defer s.finishJob(job)

	// 1) 抢占：只有把 submitted/failed 改成 building 成功，才真正开始。
	//    并发重复触发时另一个请求会抢不到，直接退出（幂等）。
	claimed, err := dalClaim(ctx, s.db, job.BuildID)
	if err != nil {
		s.logger.Error("抢占构建任务失败", "build_id", job.BuildID, "err", err)
		return
	}
	if !claimed {
		s.logger.Info("构建任务已被处理，跳过", "build_id", job.BuildID, "revision", job.Revision)
		return
	}

	startedAt := model.Now()
	s.publish(ctx, job, event.TypeBuildStarted, nil, event.BuildStartedDetail{
		Revision: job.Revision,
		BuildID:  job.BuildID,
	})

	// 2) 生成 Dockerfile。失败属于「同步阶段」错误，直接记入构建结果。
	files := dockerfileFor(s.cfg, job)
	if files.err != nil {
		s.finishFailed(ctx, job, startedAt, files.err.Error(), "")
		return
	}

	// 3) 构建镜像（带超时）。
	timeout := s.cfg.Build.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	buildCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	tail := newLogTail(int(s.cfg.Build.LogTailBytes))
	logFile := s.openBuildLog(job)
	if logFile != nil {
		defer logFile.Close()
	}

	sink := func(chunk string) {
		tail.Write(chunk)
		if logFile != nil {
			// 完整日志文件只用于排障，写失败不影响构建。
			_, _ = logFile.WriteString(chunk)
		}
	}

	res, err := s.engine.BuildImage(buildCtx, docker.BuildSpec{
		Tag:         ImageTag(job.AppID, job.Revision),
		ContextDir:  s.cfg.SourceDir(job.AppID, job.Revision),
		Dockerfile:  files.content,
		NetworkMode: s.cfg.Build.Network,
		Timeout:     timeout,
		LogSink:     sink,
	})
	if res != nil && res.LogTail != "" {
		// 引擎可能比 sink 拿到更多内容（例如 status 行），以引擎返回的为准。
		tail.Write(res.LogTail)
	}

	if err != nil {
		reason := err.Error()
		if deadline, ok := buildCtx.Deadline(); ok && !time.Now().Before(deadline) {
			reason = fmt.Sprintf("构建超时（%s）", timeout)
		}
		s.finishFailed(ctx, job, startedAt, reason, tail.String())
		return
	}

	// 4) 成功：写 built，发事件。
	imageTag := ImageTag(job.AppID, job.Revision)
	size, sizeErr := s.engine.ImageSize(ctx, imageTag)
	if sizeErr != nil {
		size = 0 // 大小拿不到不影响部署，只是事件里少个数字
	}
	if err := dalFinish(ctx, s.db, job.BuildID, RevisionBuilt, imageTag, tail.String(), ""); err != nil {
		s.logger.Error("写入构建结果失败", "build_id", job.BuildID, "err", err)
	}

	s.publish(ctx, job, event.TypeBuildSucceeded, nil, event.BuildSucceededDetail{
		Revision:       job.Revision,
		BuildID:        job.BuildID,
		DurationMS:     time.Since(startedAt).Milliseconds(),
		Image:          imageTag,
		ImageSizeBytes: size,
	})

	// 5) 交给 app 起容器。这里失败不回退镜像，只把版本标 failed 并交给 app 发 app.crashed。
	s.mu.Lock()
	onBuilt := s.onBuilt
	s.mu.Unlock()
	if onBuilt == nil {
		s.logger.Warn("未注入 OnBuilt 回调，跳过部署", "app_id", job.AppID, "revision", job.Revision)
		return
	}
	if err := onBuilt.DeployBuilt(ctx, job); err != nil {
		s.logger.Error("部署失败", "app_id", job.AppID, "revision", job.Revision, "err", err)
	}
}

// finishFailed 记录构建失败并发事件。
func (s *Service) finishFailed(ctx context.Context, job Job, startedAt time.Time, reason, logTail string) {
	logTail = event.TruncateTail(logTail, int(s.cfg.Build.LogTailBytes))
	if err := dalFinish(ctx, s.db, job.BuildID, RevisionFailed, "", logTail, reason); err != nil {
		s.logger.Error("写入构建失败结果失败", "build_id", job.BuildID, "err", err)
	}
	s.publish(ctx, job, event.TypeBuildFailed, nil, event.BuildFailedDetail{
		Revision:   job.Revision,
		BuildID:    job.BuildID,
		DurationMS: time.Since(startedAt).Milliseconds(),
		LogTail:    event.TruncateTail(logTail, s.cfg.Event.LogTailBytes),
		Reason:     reason,
	})

	// 通知应用层把状态收敛为 failed 并裁剪旧版本。
	s.mu.Lock()
	onBuilt := s.onBuilt
	s.mu.Unlock()
	if onBuilt != nil {
		onBuilt.BuildFailed(ctx, job, reason)
	}
}

// publish 是事件发布的薄封装：失败只记日志，绝不影响构建与部署。
func (s *Service) publish(ctx context.Context, job Job, typ string, container *event.ContainerRef, detail any) {
	if s.events == nil {
		return
	}
	err := s.events.Publish(ctx, event.PublishRequest{
		AppID:     job.AppID,
		Owner:     job.Owner,
		Revision:  job.Revision,
		Type:      typ,
		Container: container,
		Detail:    detail,
	})
	if err != nil {
		s.logger.Error("事件入库失败，部署继续", "type", typ, "app_id", job.AppID, "err", err)
	}
}

// dockerfileResult 是生成 Dockerfile 的结果。
type dockerfileResult struct {
	content string
	err     error
}

// dockerfileFor 按任务参数生成 Dockerfile。
func dockerfileFor(cfg *config.Config, job Job) dockerfileResult {
	content, err := GenerateDockerfile(DockerfileOptions{
		Kind:    job.Kind,
		Port:    job.Port,
		GoProxy: cfg.Build.GoProxy,
	})
	if err != nil {
		return dockerfileResult{err: err}
	}
	return dockerfileResult{content: content}
}

// openBuildLog 打开完整构建日志文件（失败返回 nil，不阻断构建）。
func (s *Service) openBuildLog(job Job) *os.File {
	path := s.cfg.BuildLogPath(job.AppID, job.Revision)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.logger.Warn("创建构建日志目录失败", "path", path, "err", err)
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		s.logger.Warn("打开构建日志文件失败", "path", path, "err", err)
		return nil
	}
	return f
}

// logTail 是「只保留尾部」的字符串缓冲。
// 构建日志可能几十 MB，而我们只入库 16KB 尾部，因此边写边裁剪。
type logTail struct {
	max int
	buf strings.Builder
}

// newLogTail 创建尾部缓冲。
func newLogTail(max int) *logTail {
	if max <= 0 {
		max = 16 << 10
	}
	return &logTail{max: max}
}

// Write 追加内容并在超限时保留后段。
func (t *logTail) Write(chunk string) {
	if chunk == "" {
		return
	}
	if t.buf.Len()+len(chunk) <= t.max {
		t.buf.WriteString(chunk)
		return
	}
	merged := t.buf.String() + chunk
	if len(merged) > t.max {
		merged = merged[len(merged)-t.max:]
	}
	t.buf.Reset()
	t.buf.WriteString(merged)
}

// String 返回当前尾部内容。
func (t *logTail) String() string { return t.buf.String() }
