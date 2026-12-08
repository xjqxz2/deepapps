// Package recycle 负责 TTL 与闲置回收。
//
// 判定逻辑做成纯函数（Decide），因为它是「时间边界」最容易出错的地方：
// 到期瞬间、从未访问过、TTL=0 永不过期、闲置关闭……这些都应该被单测钉死，
// 而不是靠在 service 里 sleep 几秒钟来验证。
package recycle

import (
	"time"

	"deepapps/internal/event"
)

// Decision 是一次回收判定的结果。
type Decision struct {
	Recycle bool   // 是否应回收
	Reason  string // 回收原因（ttl_expired / idle_timeout），未回收时为空
}

// Input 是判定所需的最小状态快照。
// 用独立结构体而不是 *app.App，是为了让判定函数不依赖数据库模型，便于单测。
type Input struct {
	Status       string     // 应用状态，只有 running 才参与回收
	ExpiresAt    *time.Time // 到期时刻，nil 表示永不过期
	LastAccessAt *time.Time // 最近活动时刻，nil 表示从未记录
}

// Decide 判定是否回收。now 由调用方传入，保证可测试。
//
// 顺序：先看 TTL（硬期限），再看闲置（软期限）。
// 两者都满足时归因为 ttl_expired——用户更容易理解「到期」而不是「闲置」。
//
// idle<=0 表示关闭闲置回收，此时只按 TTL 判定。
func Decide(in Input, now time.Time, idle time.Duration) Decision {
	// 只有运行中的应用会被回收：building 正在部署，回收会删掉半成品容器。
	if in.Status != "running" {
		return Decision{}
	}

	if in.ExpiresAt != nil && !now.Before(*in.ExpiresAt) {
		return Decision{Recycle: true, Reason: event.ReasonTTLExpired}
	}

	if idle > 0 && in.LastAccessAt != nil {
		// 用 !Before 而不是 After 取反：确保「恰好等于阈值」也算到期，
		// 否则边界值会被无限推迟（每次巡检都差一个 tick）。
		if !now.Before(in.LastAccessAt.Add(idle)) {
			return Decision{Recycle: true, Reason: event.ReasonIdleTimeout}
		}
	}

	return Decision{}
}
