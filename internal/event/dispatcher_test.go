package event

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"deepapps/internal/testutil"
	"deepapps/pkg/unixhttp"
)

// newUnixServer 在临时目录起一个 unix socket HTTP 服务，返回 socket 路径与状态码开关。
//
// 用真实 unix socket 而不是 mock http.Client：投递链路最怕的就是
// 「路径拼错」「socket 不存在」这类问题，只有真连一次才能发现。
func newUnixServer(t *testing.T, status *atomic.Int32) string {
	t.Helper()
	sock := t.TempDir() + "/event.sock"
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("监听 unix socket: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 顺带断言路径正确。
		if r.URL.Path != "/internal/appd/events" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(`{"ok":true}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

// newTestDispatcher 构造一个指向测试 socket 的投递器。
func newTestDispatcher(t *testing.T, sock string) (*Dispatcher, *Service) {
	t.Helper()
	db := testutil.NewDB(t)
	cfg := testutil.NewConfig(t)
	cfg.Event.Socket = sock
	cfg.Event.Path = "/internal/appd/events"
	cfg.Event.Timeout = 2 * time.Second

	client := unixhttp.NewClient(sock, cfg.Event.Timeout)
	d := NewDispatcher(db, cfg, client, nil)
	svc := NewService(db, cfg, d, nil)
	return d, svc
}

// TestDeliverSuccess 覆盖投递成功：标记 delivered_at，attempts 保持 0。
func TestDeliverSuccess(t *testing.T) {
	var status atomic.Int32
	status.Store(200)
	sock := newUnixServer(t, &status)
	d, svc := newTestDispatcher(t, sock)
	ctx := context.Background()

	if err := svc.Publish(ctx, PublishRequest{
		AppID: "app_x", Owner: 42, Revision: 1, Type: TypeAppStarted,
		Detail: AppStartedDetail{Revision: 1, Health: "ok"},
	}); err != nil {
		t.Fatalf("发布事件失败: %v", err)
	}

	ok, fail := d.deliverDue(ctx)
	if ok != 1 || fail != 0 {
		t.Fatalf("投递结果 ok=%d fail=%d，期望 1/0", ok, fail)
	}

	var row EventRow
	if err := d.db.Where("app_id = ?", "app_x").First(&row).Error; err != nil {
		t.Fatalf("读事件失败: %v", err)
	}
	if row.DeliveredAt == nil {
		t.Fatal("投递成功后 delivered_at 应为非空")
	}
	if row.Attempts != 0 {
		t.Fatalf("成功后 attempts 应保持 0，实际 %d", row.Attempts)
	}
}

// TestDeliverRetryBackoff 覆盖失败重试：记录 attempts 与下次重试时间。
func TestDeliverRetryBackoff(t *testing.T) {
	var status atomic.Int32
	status.Store(500)
	sock := newUnixServer(t, &status)
	d, svc := newTestDispatcher(t, sock)
	ctx := context.Background()

	if err := svc.Publish(ctx, PublishRequest{
		AppID: "app_y", Owner: 42, Revision: 1, Type: TypeBuildStarted,
		Detail: BuildStartedDetail{Revision: 1, BuildID: "bld_1"},
	}); err != nil {
		t.Fatalf("发布事件失败: %v", err)
	}

	before := time.Now()
	ok, fail := d.deliverDue(ctx)
	if ok != 0 || fail != 1 {
		t.Fatalf("投递结果 ok=%d fail=%d，期望 0/1", ok, fail)
	}

	var row EventRow
	if err := d.db.Where("app_id = ?", "app_y").First(&row).Error; err != nil {
		t.Fatalf("读事件失败: %v", err)
	}
	if row.DeliveredAt != nil {
		t.Fatal("失败时不应标记 delivered_at")
	}
	if row.Attempts != 1 {
		t.Fatalf("attempts=%d，期望 1", row.Attempts)
	}
	if row.NextAttemptAt == nil {
		t.Fatal("失败后应写入 next_attempt_at")
	}
	// 第一次退避是 1s（来自配置），允许一点时钟误差。
	want := before.Add(d.cfg.Event.RetryDelays[0])
	if row.NextAttemptAt.Before(want.Add(-2*time.Second)) || row.NextAttemptAt.After(want.Add(2*time.Second)) {
		t.Fatalf("next_attempt_at=%v 偏离期望 %v 太多", row.NextAttemptAt, want)
	}
	if !strings.Contains(row.LastError, "HTTP 500") {
		t.Fatalf("last_error=%q，应包含 HTTP 500", row.LastError)
	}

	// 退避窗口内不应该重复投递。
	if ok, fail := d.deliverDue(ctx); ok != 0 || fail != 0 {
		t.Fatalf("退避窗口内不应投递，实际 ok=%d fail=%d", ok, fail)
	}
}

// TestDeliverGivesUp 覆盖「重试次数用尽后放弃」。
//
// 把退避间隔改成 1ns，连续投递直到 attempts 超过上限；
// 之后该事件应该被查询条件排除（attempts <= maxAttempts），不再产生投递。
func TestDeliverGivesUp(t *testing.T) {
	var status atomic.Int32
	status.Store(503)
	sock := newUnixServer(t, &status)
	d, svc := newTestDispatcher(t, sock)
	// 缩短退避，避免单测真的等 1s/5s/30s。
	d.cfg.Event.RetryDelays = []time.Duration{time.Nanosecond, time.Nanosecond}
	d.maxAttempts = len(d.cfg.Event.RetryDelays)
	ctx := context.Background()

	if err := svc.Publish(ctx, PublishRequest{
		AppID: "app_z", Owner: 42, Revision: 2, Type: TypeBuildFailed,
		Detail: BuildFailedDetail{Revision: 2, BuildID: "bld_2", Reason: "boom"},
	}); err != nil {
		t.Fatalf("发布事件失败: %v", err)
	}

	// 第 1 次失败 → attempts=1；第 2 次失败 → attempts=2；第 3 次失败 → attempts=3 > max(2) 放弃。
	for i := 0; i < 3; i++ {
		d.deliverDue(ctx)
		time.Sleep(time.Millisecond)
	}

	var row EventRow
	if err := d.db.Where("app_id = ?", "app_z").First(&row).Error; err != nil {
		t.Fatalf("读事件失败: %v", err)
	}
	if row.Attempts != 3 {
		t.Fatalf("attempts=%d，期望 3（2 次重试 + 1 次放弃判定）", row.Attempts)
	}
	if row.DeliveredAt != nil {
		t.Fatal("放弃的事件不应标记已投递")
	}

	// 放弃之后不应再出现在待投递列表里。
	apps, err := dalPendingApps(ctx, d.db, d.maxAttempts)
	if err != nil {
		t.Fatalf("查询待投递失败: %v", err)
	}
	for _, id := range apps {
		if id == "app_z" {
			t.Fatal("已放弃的事件不应再被投递")
		}
	}
}

// TestPerAppOrdering 覆盖「同一 app 只发序号最小的那条」。
func TestPerAppOrdering(t *testing.T) {
	var status atomic.Int32
	status.Store(200)
	sock := newUnixServer(t, &status)
	d, svc := newTestDispatcher(t, sock)
	ctx := context.Background()

	for i := 1; i <= 3; i++ {
		if err := svc.Publish(ctx, PublishRequest{
			AppID: "app_ord", Owner: 42, Revision: uint32(i), Type: TypeBuildStarted,
			Detail: BuildStartedDetail{Revision: uint32(i), BuildID: "bld"},
		}); err != nil {
			t.Fatalf("发布事件 %d 失败: %v", i, err)
		}
	}

	// 一轮只应该投递 seq=1；投递成功后会 Notify，下一轮才轮到 2。
	if ok, _ := d.deliverDue(ctx); ok != 1 {
		t.Fatalf("一轮应只投递 1 条，实际 %d", ok)
	}

	var first EventRow
	if err := d.db.Where("app_id = ? AND seq = ?", "app_ord", 1).First(&first).Error; err != nil {
		t.Fatalf("读 seq=1 失败: %v", err)
	}
	if first.DeliveredAt == nil {
		t.Fatal("应优先投递序号最小的事件")
	}
	var third EventRow
	if err := d.db.Where("app_id = ? AND seq = ?", "app_ord", 3).First(&third).Error; err != nil {
		t.Fatalf("读 seq=3 失败: %v", err)
	}
	if third.DeliveredAt != nil {
		t.Fatal("后发事件不应越过前一条被投递")
	}
}

// TestSeqMonotonic 覆盖 seq 单调递增与「重启后续号」（从库里 MAX+1 继续）。
func TestSeqMonotonic(t *testing.T) {
	var status atomic.Int32
	status.Store(200)
	sock := newUnixServer(t, &status)
	_, svc := newTestDispatcher(t, sock)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if err := svc.Publish(ctx, PublishRequest{
			AppID: "app_seq", Owner: 7, Revision: 1, Type: TypeAppStarted,
			Detail: AppStartedDetail{Revision: 1, Health: "ok"},
		}); err != nil {
			t.Fatalf("发布失败: %v", err)
		}
	}

	// 模拟「进程重启」：换一个 Service 实例，序号必须从库里继续，不能从 1 重来。
	svc2 := NewService(svc.db, svc.cfg, svc.dispatcher, nil)
	if err := svc2.Publish(ctx, PublishRequest{
		AppID: "app_seq", Owner: 7, Revision: 1, Type: TypeAppStopped,
		Detail: AppStoppedDetail{Revision: 1, Reason: ReasonRequested},
	}); err != nil {
		t.Fatalf("重启后发布失败: %v", err)
	}

	var seqs []int64
	if err := svc.db.Model(&EventRow{}).Where("app_id = ?", "app_seq").
		Order("seq ASC").Pluck("seq", &seqs).Error; err != nil {
		t.Fatalf("查询序号失败: %v", err)
	}
	want := []int64{1, 2, 3, 4}
	if len(seqs) != len(want) {
		t.Fatalf("序号数量=%d，期望 %d", len(seqs), len(want))
	}
	for i := range want {
		if seqs[i] != want[i] {
			t.Fatalf("序号=%v，期望 %v", seqs, want)
		}
	}
}

// TestTruncateTail 覆盖日志尾部截断（含 UTF-8 边界）。
func TestTruncateTail(t *testing.T) {
	if got := TruncateTail("abcdef", 10); got != "abcdef" {
		t.Fatalf("未超限不应截断: %q", got)
	}
	if got := TruncateTail("abcdef", 3); got != "def" {
		t.Fatalf("应保留尾部后 3 字节: %q", got)
	}
	// 中文 3 字节：截 4 字节只能保留最后 1 个完整字符。
	if got := TruncateTail("中文测试", 4); got != "试" && got != "测试" {
		t.Fatalf("截断后必须是合法 UTF-8，实际 %q", got)
	}
}
