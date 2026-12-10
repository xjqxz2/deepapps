package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// ErrColdStartTimeout 表示冷启动在超时前没有进入运行态。
var ErrColdStartTimeout = errors.New("cold start timeout")

// EnsureRunning 保证应用处于运行态，必要时**按需冷启动**。
//
// 语义：TTL 到期后容器已经被回收（停 + 删，镜像与源码保留），
// 但用户随时可能再打开那个链接——这时不能给他 503，而是把容器重新拉起来。
//
// 没有 owner 参数：调用方是公网路径（只知道 app_id），可见性由「知道 app_id」决定，
// 与 /apps/ 网关的假设一致；冷启动使用应用自己的 owner。
//
// 并发：同一应用用 per-app 锁串行化，避免一次刷新触发多次启动。
func (s *Service) EnsureRunning(ctx context.Context, appID string, wait time.Duration) (ResolvedTarget, error) {
	var a App
	if err := s.db.WithContext(ctx).Where("id = ?", appID).First(&a).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ResolvedTarget{}, ErrNotFound
		}
		return ResolvedTarget{}, err
	}

	switch a.Status {
	case StatusRunning:
		return s.ResolveRunning(ctx, appID)
	case StatusBuilding, StatusStarting:
		// 正在启动中：等它，而不是再触发一次。
		return s.awaitRunning(ctx, appID, wait)
	case StatusStopped, StatusRecycled:
		// 只有这两种状态可以冷启动：失败的应用需要重新部署，不能盲目拉起。
	default:
		return ResolvedTarget{Status: a.Status}, ErrNotRunning
	}

	// 冷启动：复用正常的 start 流程（会重建容器、等健康检查、重置 TTL）。
	if _, err := s.Start(ctx, a.Owner, appID); err != nil {
		if errors.Is(err, ErrInvalidState) {
			// 并发下别人已经启动了，按等待处理。
			return s.awaitRunning(ctx, appID, wait)
		}
		return ResolvedTarget{Status: a.Status}, err
	}
	return s.awaitRunning(ctx, appID, wait)
}

// awaitRunning 轮询直到应用可转发或超时。
func (s *Service) awaitRunning(ctx context.Context, appID string, wait time.Duration) (ResolvedTarget, error) {
	if wait <= 0 {
		wait = 20 * time.Second
	}
	deadline := time.Now().Add(wait)

	for {
		if ctx.Err() != nil {
			return ResolvedTarget{}, ctx.Err()
		}
		target, err := s.ResolveRunning(ctx, appID)
		if err == nil {
			return target, nil
		}
		if errors.Is(err, ErrNotFound) {
			return ResolvedTarget{}, err
		}
		if time.Now().After(deadline) {
			return ResolvedTarget{Status: "starting"}, fmt.Errorf("%w（%s）", ErrColdStartTimeout, wait)
		}
		select {
		case <-ctx.Done():
			return ResolvedTarget{}, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
