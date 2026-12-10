package app

import (
	"context"
	"os"
	"sort"
	"time"

	"deepapps/internal/build"
	"deepapps/internal/model"
)

// RetainSet 计算保留集合。
//
// 规则（SPEC 6.6）：保留集合 = 「当前正在运行的 revision」∪「最近 keep 个 revision」。
//
// 为什么「运行中」要单独并入：保留是按**版本号大小**取最新的 N 个，
// 而回滚会把运行版本换成一个更老的号。只按数字裁剪就会把正在跑的镜像删掉——
// Docker 会保留已用镜像的层，但 tag 会消失，下次重启或回滚立刻踩空。
//
// 纯函数，便于单测覆盖「运行中是最老版本」「版本数不足 keep」等边界。
func RetainSet(revisions []uint32, running uint32, keep int) map[uint32]bool {
	if keep < 1 {
		keep = 1
	}
	// 复制后排序，避免修改调用方切片（调用方可能还要用它遍历）。
	sorted := make([]uint32, len(revisions))
	copy(sorted, revisions)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] > sorted[j] })

	out := make(map[uint32]bool, keep+1)
	for i := 0; i < len(sorted) && i < keep; i++ {
		out[sorted[i]] = true
	}
	if running > 0 {
		out[running] = true
	}
	return out
}

// prune 执行一次保留裁剪：删掉不在保留集合里的源码目录与镜像。
//
// 调用时机：每次部署结束（成功或失败都调）。失败只记日志，绝不影响部署结论。
func (s *Service) prune(ctx context.Context, a *App) {
	revs, err := s.builds.ListByApp(ctx, a.ID)
	if err != nil {
		s.logger.Warn("裁剪时读取版本失败", "app_id", a.ID, "err", err)
		return
	}
	if len(revs) == 0 {
		return
	}

	numbers := make([]uint32, 0, len(revs))
	for _, b := range revs {
		numbers = append(numbers, b.Revision)
	}
	running := uint32(0)
	if a.Status == StatusRunning {
		running = a.Revision
	}
	keep := RetainSet(numbers, running, s.cfg.Recycle.RetainRevisions)

	for _, b := range revs {
		// 双保险：即使算错集合，也绝不删正在运行的版本。
		if b.Status == build.RevisionRunning || b.Revision == running {
			continue
		}
		if keep[b.Revision] {
			continue
		}

		// 源码目录：删不掉只记日志（可能是权限问题），不影响镜像裁剪。
		if dir := s.cfg.SourceDir(a.ID, b.Revision); dir != "" {
			if err := os.RemoveAll(dir); err != nil {
				s.logger.Warn("删除旧源码目录失败", "app_id", a.ID, "revision", b.Revision, "err", err)
			}
		}
		// 镜像：不存在也算成功（可能已被手动删除）。
		// 注意不要只依赖 builds.image 列：该列由构建写入，若为空（历史数据/收养数据），
		// 按命名规则也能推导出同一个 tag——少推导一次就会漏删镜像，把磁盘慢慢撑满。
		if tag := imageTagOf(a, b); tag != "" {
			if err := s.engine.RemoveImage(ctx, tag); err != nil {
				s.logger.Warn("删除旧镜像失败", "image", tag, "err", err)
				continue
			}
		}
		s.logger.Info("已裁剪旧版本", "app_id", a.ID, "revision", b.Revision)
	}
}

// imageTagOf 返回某版本对应的镜像名。
// 优先用库里记录的列；列缺失时按 deepapps/<app_id>:r<N> 推导。
func imageTagOf(a *App, b build.Build) string {
	if b.Image != "" {
		return b.Image
	}
	if b.Revision == 0 {
		return ""
	}
	return build.ImageTag(a.ID, b.Revision)
}

// Touch 更新「最近活动时间」，供闲置回收判定使用。
//
// 触发来源有两个：
//  1. start/restart/rollback 成功（部署即一次活动）；
//  2. 回收巡检发现容器网卡计数有增长（说明有人在访问）。
//
// 只更新这一列，绝不整行写回——对账线程也会写这一列，整行写回会互相覆盖。
func (s *Service) Touch(ctx context.Context, appID string) error {
	now := model.Now()

	// 滑动过期：每次使用都把到期时间推到「现在 + TTL」。
	// 语义是「从最后一次使用开始算存活时间」，而不是从启动时刻固定算——
	// 否则用户第 23 小时才用一次，第 24 小时就被回收，体验很差。
	//
	// 先读 ttl（一次主键查询，调用方已做节流），再按需更新 expires_at。
	var row struct {
		TTL       int        `gorm:"column:ttl_seconds"`
		ExpiresAt *time.Time `gorm:"column:expires_at"`
	}
	if err := s.db.WithContext(ctx).Model(&App{}).
		Select("ttl_seconds, expires_at").
		Where("id = ?", appID).Take(&row).Error; err != nil {
		// 查不到就只更新活动时间，不因为一次读失败把调用方带崩。
		return dalUpdate(ctx, s.db, appID, map[string]any{"last_access_at": now})
	}

	fields := map[string]any{"last_access_at": now}
	if row.TTL > 0 {
		fields["expires_at"] = now.Add(time.Duration(row.TTL) * time.Second)
	}
	return dalUpdate(ctx, s.db, appID, fields)
}

// ResetExpiry 按 TTL 重新计算到期时间（start/restart/rollback 成功后调用）。
// ttl_seconds=0 表示永不过期，此时写 NULL。
func (s *Service) ResetExpiry(ctx context.Context, a *App) error {
	if a == nil {
		return nil
	}
	if a.TTLSeconds <= 0 {
		return dalUpdate(ctx, s.db, a.ID, map[string]any{"expires_at": nil})
	}
	expires := model.Now().Add(time.Duration(a.TTLSeconds) * time.Second)
	return dalUpdate(ctx, s.db, a.ID, map[string]any{"expires_at": expires})
}
