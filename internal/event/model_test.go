package event

import (
	"context"
	"testing"

	"deepapps/internal/testutil"
)

// TestDalCountUndeliveredExcludesAbandoned 覆盖 /healthz 的积压计数口径：
// 已放弃的事件（attempts 超过重试上限）不应算作「待投递」，否则健康检查长期假告警。
func TestDalCountUndeliveredExcludesAbandoned(t *testing.T) {
	db := testutil.NewDB(t)
	ctx := context.Background()
	const maxAttempts = 5

	rows := []EventRow{
		{ID: "evt_1", AppID: "app_a", Seq: 1, Type: TypeBuildStarted, Payload: "{}", Attempts: 0},
		{ID: "evt_2", AppID: "app_a", Seq: 2, Type: TypeAppStarted, Payload: "{}", Attempts: 3},
		// 已放弃：attempts 超过上限，不应计入
		{ID: "evt_3", AppID: "app_b", Seq: 1, Type: TypeBuildFailed, Payload: "{}", Attempts: 6},
	}
	for i := range rows {
		if err := dalInsertEvent(ctx, db, &rows[i]); err != nil {
			t.Fatalf("插入事件失败: %v", err)
		}
	}

	got, err := dalCountUndelivered(ctx, db, maxAttempts)
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if got != 2 {
		t.Fatalf("待投递数=%d，期望 2（已放弃的那条不该计入）", got)
	}
}

// TestDalAbandonBeforeLast 覆盖删除应用时的历史事件放弃逻辑：
// 只保留最后一条（app.deleted），其余标记放弃。
func TestDalAbandonBeforeLast(t *testing.T) {
	db := testutil.NewDB(t)
	ctx := context.Background()

	for i := 1; i <= 3; i++ {
		row := EventRow{
			ID: "evt_del_" + string(rune('0'+i)), AppID: "app_x",
			Seq: int64(i), Type: TypeBuildStarted, Payload: "{}",
		}
		if err := dalInsertEvent(ctx, db, &row); err != nil {
			t.Fatalf("插入失败: %v", err)
		}
	}

	n, err := dalAbandonBeforeLast(ctx, db, "app_x", 6)
	if err != nil {
		t.Fatalf("放弃失败: %v", err)
	}
	if n != 2 {
		t.Fatalf("放弃条数=%d，期望 2", n)
	}

	var last EventRow
	if err := db.Where("app_id = ? AND seq = ?", "app_x", 3).First(&last).Error; err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if last.Attempts != 0 {
		t.Fatalf("最后一条（app.deleted）不应被放弃，attempts=%d", last.Attempts)
	}
}
