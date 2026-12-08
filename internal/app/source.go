package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"deepapps/internal/build"
	"deepapps/internal/model"
	"deepapps/pkg/tarload"
)

// SourceResult 是源码上传的结果。
type SourceResult struct {
	Revision    uint32 // 新分配的版本号
	SourceBytes int64  // 实际写入的字节数
	FileCount   int    // 实际写入的文件数
}

// SaveSource 把上传的 tar 流落盘为一个**新版本**。
//
// 顺序（每一步都在失败时回滚，不留脏目录）：
//  1. 解包到临时目录并做路径/体量校验；
//  2. 校验该 kind 的必需文件（static 必须有 index.html 等）；
//  3. 分配版本号（此时才落库，避免解包失败也占用版本号）；
//  4. 原子 rename 到 src/<app_id>/r<N>/。
//
// 注意：上传源码**不改变** app.revision——只有部署成功才算「当前版本」。
func (s *Service) SaveSource(ctx context.Context, owner uint64, id string, r io.Reader) (*SourceResult, error) {
	unlock := s.lock(id)
	defer unlock()

	a, err := dalGetForOwner(ctx, s.db, id, owner)
	if err != nil {
		return nil, err
	}
	if a.Status == StatusBuilding {
		// 构建中允许继续上传（会排到下一个版本），但为了语义清晰这里直接拒绝：
		// 否则用户在构建过程中连点两次上传会产生两个空版本，列表很乱。
		return nil, fmt.Errorf("%w: 构建中，请等构建结束再上传", ErrInvalidState)
	}

	root := s.cfg.SourceRoot(a.ID)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("创建源码根目录: %w", err)
	}

	tmpDir := filepath.Join(root, ".tmp-"+model.ULIDSuffix(model.NewBuildID()))
	res, err := tarload.Unpack(ctx, r, tmpDir, tarload.Limits{
		MaxBytes:     s.cfg.Build.UnpackMaxBytes,
		MaxFileBytes: s.cfg.Build.SourceMaxBytes,
		MaxFiles:     s.cfg.Build.UnpackMaxFiles,
	})
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, mapTarErr(err)
	}

	// 必需文件校验：在这里拦住，比让用户等构建跑完才发现要友好得多。
	if err := checkRequiredFiles(a.Kind, res); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, err
	}

	// 分配版本号：此时才落库。
	b, err := s.builds.AllocateRevision(ctx, a.ID, res.Bytes)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, err
	}

	target := s.cfg.SourceDir(a.ID, b.Revision)
	if err := os.Rename(tmpDir, target); err != nil {
		_ = os.RemoveAll(tmpDir)
		// 版本号已经落库但源码没到位：把该版本标失败，避免它被当成待构建任务。
		_ = s.builds.MarkDeployFailed(ctx, a.ID, b.Revision, "源码落盘失败")
		return nil, fmt.Errorf("源码落盘失败: %w", err)
	}

	s.logger.Info("源码已上传", "app_id", a.ID, "revision", b.Revision,
		"files", res.FileCount, "bytes", res.Bytes, "skipped", res.Skipped)

	return &SourceResult{Revision: b.Revision, SourceBytes: res.Bytes, FileCount: res.FileCount}, nil
}

// checkRequiredFiles 校验该 kind 的必需文件是否齐全。
func checkRequiredFiles(kind string, res tarload.Result) error {
	required := build.RequiredFiles(kind)
	if len(required) == 0 {
		return nil
	}
	for _, name := range required {
		if res.HasFile(name) {
			return nil
		}
	}
	return fmt.Errorf("%w: %s 类型的应用缺少必需文件（需要其中之一：%v）",
		ErrInvalidArgument, kind, required)
}

// mapTarErr 把解包错误映射成对外的业务错误。
// 体积问题要映射成 source_too_large，路径问题要映射成 invalid_argument，
// 否则调用方只能看到 500 而不知道该改什么。
func mapTarErr(err error) error {
	switch {
	case isTarErr(err, tarload.ErrTooLarge), isTarErr(err, tarload.ErrTooManyFiles):
		return fmt.Errorf("%w: %v", ErrSourceTooLarge, err)
	case isTarErr(err, tarload.ErrUnsafePath), isTarErr(err, tarload.ErrEmpty):
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	case err == context.Canceled || err == context.DeadlineExceeded:
		return err
	default:
		return err
	}
}

// isTarErr 判断错误链里是否包含目标哨兵错误。
func isTarErr(err, target error) bool {
	for err != nil {
		if err == target {
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// TriggerBuild 触发构建（部署）。
//
// 幂等：同一版本已在排队/构建中时返回既有的 build_id，不重复入队。
// 状态：成功入队后把 app.status 改成 building；入队失败（队列满）则不改状态。
func (s *Service) TriggerBuild(ctx context.Context, owner uint64, id string, revision uint32) (*build.Build, error) {
	unlock := s.lock(id)
	defer unlock()

	a, err := dalGetForOwner(ctx, s.db, id, owner)
	if err != nil {
		return nil, err
	}

	pending, err := s.builds.PickPending(ctx, a.ID, revision)
	if err != nil {
		if err == build.ErrNotFound {
			return nil, fmt.Errorf("%w: 版本 r%d 不存在", ErrInvalidArgument, revision)
		}
		// ErrNoPending 的文案已经足够清楚（含「状态为 X，不能重复构建」）。
		return nil, fmt.Errorf("%w: %v", ErrInvalidState, err)
	}

	// 已经在途：直接返回既有记录，调用方拿到的 build_id 与首次一致。
	if buildID, ok := s.builds.InFlight(a.ID, pending.Revision); ok {
		if b, err := s.builds.Get(ctx, a.ID, buildID); err == nil {
			return b, nil
		}
	}

	job := build.Job{
		AppID:    a.ID,
		Owner:    a.Owner,
		Revision: pending.Revision,
		BuildID:  pending.ID,
		Kind:     a.Kind,
		Port:     a.Port,
	}
	if err := s.builds.Enqueue(job); err != nil {
		if err == build.ErrQueueFull {
			return nil, fmt.Errorf("%w: 构建队列已满，请稍后重试", ErrQuotaExceeded)
		}
		return nil, err
	}

	// 入队成功后才改状态：避免「队列满但应用卡在 building」的僵死态。
	if err := dalUpdate(ctx, s.db, a.ID, map[string]any{
		"status":     StatusBuilding,
		"last_error": "",
	}); err != nil {
		return nil, err
	}
	a.Status = StatusBuilding
	return pending, nil
}

// SourceExists 判断某版本的源码目录是否还在（构建前置校验与排障用）。
func (s *Service) SourceExists(a *App, revision uint32) bool {
	info, err := os.Stat(s.cfg.SourceDir(a.ID, revision))
	return err == nil && info.IsDir()
}
