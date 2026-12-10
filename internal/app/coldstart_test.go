package app

import (
	"context"
	"testing"
	"time"
)

// TestEnsureRunningColdStart 覆盖「TTL 到期回收后，下次访问自动拉起」。
//
// 这是用户明确要的语义：生命周期到了容器被关掉，但链接还能用——
// 再打开时冷启动，而不是给 503。
func TestEnsureRunningColdStart(t *testing.T) {
	st := newStack(t)
	a := st.createApp(t, "cold-start")
	rev := st.publishRevision(t, a)
	st.deployRevision(t, a, rev)

	// 模拟 TTL 到期被回收：状态 recycled、容器被删。
	if err := st.apps.Recycle(context.Background(), mustLoad(t, st, a.ID), "ttl_expired", 3600); err != nil {
		t.Fatalf("回收失败: %v", err)
	}
	before := mustLoad(t, st, a.ID)
	if before.Status != StatusRecycled {
		t.Fatalf("回收后状态=%s", before.Status)
	}

	// 再次访问：应自动拉起。
	target, err := st.apps.EnsureRunning(context.Background(), a.ID, 10*time.Second)
	if err != nil {
		t.Fatalf("冷启动失败: %v", err)
	}
	if target.IP == "" {
		t.Fatal("冷启动后应拿到容器 IP")
	}

	after := mustLoad(t, st, a.ID)
	if after.Status != StatusRunning {
		t.Fatalf("冷启动后状态=%s，期望 running", after.Status)
	}
	// 冷启动要重置 TTL：否则刚拉起来又立刻过期。
	if after.ExpiresAt == nil || !after.ExpiresAt.After(time.Now()) {
		t.Fatalf("冷启动后应重置到期时间，实际 %v", after.ExpiresAt)
	}
}

// TestEnsureRunningSkipsFailed 覆盖失败的应用：不能盲目拉起。
func TestEnsureRunningSkipsFailed(t *testing.T) {
	st := newStack(t)
	a := st.createApp(t, "failed-app")
	if err := st.db.Model(&App{}).Where("id = ?", a.ID).Update("status", StatusFailed).Error; err != nil {
		t.Fatalf("改状态: %v", err)
	}

	if _, err := st.apps.EnsureRunning(context.Background(), a.ID, 2*time.Second); !isErr(err, ErrNotRunning) {
		t.Fatalf("失败状态应返回 ErrNotRunning，实际 %v", err)
	}
}

// TestEnsureRunningUnknownApp 覆盖未知 app_id。
func TestEnsureRunningUnknownApp(t *testing.T) {
	st := newStack(t)
	if _, err := st.apps.EnsureRunning(context.Background(), "app_不存在", time.Second); !isErr(err, ErrNotFound) {
		t.Fatalf("应返回 ErrNotFound，实际 %v", err)
	}
}

// TestTouchExtendsExpiry 覆盖滑动过期：每次使用把到期时间推到「现在 + TTL」。
//
// 用户的原话：1 天存活，期间用了就顺延；最后一次使用在半天时，
// 到期应该是 1 天 + 半天 = 1.5 天。
func TestTouchExtendsExpiry(t *testing.T) {
	st := newStack(t)
	a := st.createApp(t, "sliding-ttl")
	rev := st.publishRevision(t, a)
	st.deployRevision(t, a, rev)

	loaded := mustLoad(t, st, a.ID)
	first := *loaded.ExpiresAt

	// 等一会儿再 touch，到期时间必须往后推。
	time.Sleep(1100 * time.Millisecond)
	if err := st.apps.Touch(context.Background(), a.ID); err != nil {
		t.Fatalf("touch 失败: %v", err)
	}

	after := mustLoad(t, st, a.ID)
	if !after.ExpiresAt.After(first) {
		t.Fatalf("使用后到期时间应顺延：before=%v after=%v", first, *after.ExpiresAt)
	}
	// 顺延幅度应约等于 TTL，而不是原样不动。
	delta := after.ExpiresAt.Sub(first)
	if delta < 900*time.Millisecond {
		t.Fatalf("顺延幅度只有 %v，不符合滑动语义", delta)
	}
}

// mustLoad 读一条应用，失败即 fail。
func mustLoad(t *testing.T, st *testStack, id string) *App {
	t.Helper()
	a, err := dalGetByID(context.Background(), st.db, id)
	if err != nil {
		t.Fatalf("读取应用失败: %v", err)
	}
	return a
}
