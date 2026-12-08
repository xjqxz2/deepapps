package recycle

import (
	"testing"
	"time"

	"deepapps/internal/event"
)

// TestDecideTTL 覆盖 TTL 判定的三个边界：未到期、恰好到期、已过期。
func TestDecideTTL(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	expired := now.Add(-time.Second)
	exact := now
	future := now.Add(time.Second)

	cases := []struct {
		name       string
		input      Input
		want       bool
		wantReason string
	}{
		{
			name:  "未到期的应用不回收",
			input: Input{Status: "running", ExpiresAt: &future},
			want:  false,
		},
		{
			name:       "恰好到期即回收（边界包含）",
			input:      Input{Status: "running", ExpiresAt: &exact},
			want:       true,
			wantReason: event.ReasonTTLExpired,
		},
		{
			name:       "已过期回收",
			input:      Input{Status: "running", ExpiresAt: &expired},
			want:       true,
			wantReason: event.ReasonTTLExpired,
		},
		{
			name:  "expires_at 为空表示永不过期",
			input: Input{Status: "running", ExpiresAt: nil},
			want:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Decide(tc.input, now, 30*time.Minute)
			if got.Recycle != tc.want {
				t.Fatalf("Recycle=%v，期望 %v", got.Recycle, tc.want)
			}
			if tc.want && got.Reason != tc.wantReason {
				t.Fatalf("Reason=%q，期望 %q", got.Reason, tc.wantReason)
			}
		})
	}
}

// TestDecideIdle 覆盖闲置判定的边界与开关。
func TestDecideIdle(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	idle := 30 * time.Minute

	before := now.Add(-idle - time.Second) // 超过阈值
	exact := now.Add(-idle)                // 恰好等于阈值
	fresh := now.Add(-time.Minute)         // 刚访问过

	cases := []struct {
		name       string
		last       *time.Time
		idle       time.Duration
		want       bool
		wantReason string
	}{
		{"超过闲置阈值即回收", &before, idle, true, event.ReasonIdleTimeout},
		{"恰好达到阈值即回收（边界包含）", &exact, idle, true, event.ReasonIdleTimeout},
		{"刚访问过不回收", &fresh, idle, false, ""},
		{"从未记录活动时间时保守不回收", nil, idle, false, ""},
		{"idle=0 表示关闭闲置回收", &before, 0, false, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Decide(Input{Status: "running", LastAccessAt: tc.last}, now, tc.idle)
			if got.Recycle != tc.want {
				t.Fatalf("Recycle=%v，期望 %v", got.Recycle, tc.want)
			}
			if tc.want && got.Reason != tc.wantReason {
				t.Fatalf("Reason=%q，期望 %q", got.Reason, tc.wantReason)
			}
		})
	}
}

// TestDecideOnlyRunning 覆盖「非运行态不回收」：构建中/已停止/已回收都不该被删容器。
func TestDecideOnlyRunning(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)

	for _, status := range []string{"stopped", "building", "starting", "failed", "recycled"} {
		t.Run(status, func(t *testing.T) {
			got := Decide(Input{Status: status, ExpiresAt: &past, LastAccessAt: &past}, now, time.Minute)
			if got.Recycle {
				t.Fatalf("状态 %s 不应被回收", status)
			}
		})
	}
}

// TestDecidePreferTTL 覆盖「同时满足时归因为 TTL」。
func TestDecidePreferTTL(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	past := now.Add(-2 * time.Hour)

	got := Decide(Input{Status: "running", ExpiresAt: &past, LastAccessAt: &past}, now, time.Minute)
	if !got.Recycle || got.Reason != event.ReasonTTLExpired {
		t.Fatalf("期望 ttl_expired，实际 %+v", got)
	}
}
