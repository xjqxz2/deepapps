package app

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"deepapps/internal/docker"
)

// ResolvedTarget 是网关转发所需的最小信息。
type ResolvedTarget struct {
	IP     string // 容器在 dt-u<uid> 网络内的 IPv4
	Port   int    // 容器内监听端口
	Status string // 应用状态，供调用方区分「不存在」与「没运行」
}

// ResolveRunning 按 app_id 解析出当前可转发的后端。
//
// 这是网关的唯一入口：它拿不到 owner（公网路径里只有 app_id），
// 所以这里按主键查，不做 owner 过滤——可见性由「知道 app_id」决定，
// 与 deeptalk 生成的分享链接同一个假设。
//
// 关键判断都以 Docker 实况为准：库里的 status 可能滞后（例如容器刚崩），
// 而网关直接把用户流量送过去，送错就是 502。
func (s *Service) ResolveRunning(ctx context.Context, appID string) (ResolvedTarget, error) {
	var a App
	err := s.db.WithContext(ctx).Where("id = ?", appID).First(&a).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ResolvedTarget{}, ErrNotFound
		}
		return ResolvedTarget{}, err
	}

	if a.Status != StatusRunning || a.ContainerName == "" {
		return ResolvedTarget{Status: a.Status}, ErrNotRunning
	}

	// 3 秒够 Docker 返回，也不会让一次卡住的 inspect 拖垮整个网关请求。
	view, err := s.inspectWithTimeout(ctx, a.ContainerName, NetworkName(a.Owner), 3*time.Second)
	if err != nil {
		if errors.Is(err, docker.ErrNotFound) {
			return ResolvedTarget{Status: a.Status}, ErrNotRunning
		}
		return ResolvedTarget{}, err
	}
	if view.State != "running" || view.IP == "" {
		return ResolvedTarget{Status: a.Status}, ErrNotRunning
	}

	return ResolvedTarget{IP: view.IP, Port: a.Port, Status: a.Status}, nil
}
