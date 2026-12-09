package event

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
)

// EventRow 是事件 outbox 的一行。
//
// 表里既存「待投递」也存「已投递」，因为回调失败必须能跨进程重启续投：
// 只放内存队列的话，进程一重启就丢事件，deeptalk 永远等不到 app.started。
type EventRow struct {
	ID            string     `gorm:"column:id;primaryKey;type:text"`                  // evt_ + ULID
	AppID         string     `gorm:"column:app_id;type:text;not null;index"`          // 所属应用
	Seq           int64      `gorm:"column:seq;not null"`                             // 每 app 单调递增
	Type          string     `gorm:"column:type;type:text;not null"`                  // 事件类型
	Payload       string     `gorm:"column:payload;type:text;not null"`               // 完整回调 JSON
	DeliveredAt   *time.Time `gorm:"column:delivered_at"`                             // 投递成功时刻，NULL 表示未投递
	Attempts      int        `gorm:"column:attempts;not null;default:0"`              // 已尝试次数
	LastError     string     `gorm:"column:last_error;type:text;not null;default:''"` // 最后一次错误
	NextAttemptAt *time.Time `gorm:"column:next_attempt_at"`                          // 下次可尝试时刻
	CreatedAt     time.Time  `gorm:"column:created_at;not null"`                      // 入库时刻
}

// TableName 指定表名。
func (EventRow) TableName() string { return "events" }

// Migrate 建表（仅测试与本地开发使用，生产走 migrations/0001_init.sql）。
func Migrate(db *gorm.DB) error {
	return db.AutoMigrate(&EventRow{})
}

// dalNextSeq 取该应用下一个序号。
// 必须在事务里调用：SQLite 只有单写者，事务内 MAX+1 才能保证不重号，
// 唯一索引 uk_events_app_seq 是最后的兜底。
func dalNextSeq(ctx context.Context, tx *gorm.DB, appID string) (int64, error) {
	var maxSeq int64
	row := tx.WithContext(ctx).Raw(
		"SELECT COALESCE(MAX(seq), 0) FROM events WHERE app_id = ?", appID).Row()
	if err := row.Scan(&maxSeq); err != nil {
		return 0, err
	}
	return maxSeq + 1, nil
}

// dalInsertEvent 写入一条事件。
func dalInsertEvent(ctx context.Context, tx *gorm.DB, row *EventRow) error {
	return tx.WithContext(ctx).Create(row).Error
}

// dalPendingApps 列出还有未投递事件的应用。
// attempts <= maxAttempts 用于排除已经放弃投递的事件（process 里会把 attempts 加到 max+1）。
func dalPendingApps(ctx context.Context, db *gorm.DB, maxAttempts int) ([]string, error) {
	var appIDs []string
	err := db.WithContext(ctx).Model(&EventRow{}).
		Where("delivered_at IS NULL AND attempts <= ?", maxAttempts).
		Distinct().Pluck("app_id", &appIDs).Error
	return appIDs, err
}

// dalFirstPending 取某应用序号最小的未投递事件。
//
// 投递顺序就是靠它保证的：永远只发「该 app 最早的那条」，
// 前一条没成功就不会把后一条发出去，deeptalk 收到的事件天然按 seq 递增。
func dalFirstPending(ctx context.Context, db *gorm.DB, appID string, maxAttempts int) (*EventRow, error) {
	var row EventRow
	err := db.WithContext(ctx).
		Where("app_id = ? AND delivered_at IS NULL AND attempts <= ?", appID, maxAttempts).
		Order("seq ASC").
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// dalMarkDelivered 标记投递成功。
func dalMarkDelivered(ctx context.Context, db *gorm.DB, id string, at time.Time) error {
	return db.WithContext(ctx).Model(&EventRow{}).
		Where("id = ?", id).
		Updates(map[string]any{"delivered_at": at, "last_error": ""}).Error
}

// dalMarkAttempt 记录一次失败的投递尝试。
func dalMarkAttempt(ctx context.Context, db *gorm.DB, id string, attempts int, nextAt *time.Time, lastErr string) error {
	return db.WithContext(ctx).Model(&EventRow{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"attempts":        attempts,
			"next_attempt_at": nextAt,
			"last_error":      lastErr,
		}).Error
}

// dalAbandonBeforeLast 把「除最后一条以外」的未投递事件标记为放弃。
//
// 用途：应用被删除后，它历史事件已经没有接收方意义（deeptalk 侧应用也没了），
// 继续按 6 次退避重试只是白耗；但**最后一条 app.deleted 必须保留**，
// 所以这里用「seq < MAX(seq)」而不是全删。
func dalAbandonBeforeLast(ctx context.Context, db *gorm.DB, appID string, giveUpAttempt int) (int64, error) {
	// 先取该 app 最大 seq，再用它做条件更新（SQLite 支持子查询，但显式取一次更好排错）。
	var maxSeq int64
	row := db.WithContext(ctx).Raw("SELECT COALESCE(MAX(seq), 0) FROM events WHERE app_id = ?", appID).Row()
	if err := row.Scan(&maxSeq); err != nil {
		return 0, err
	}
	if maxSeq <= 0 {
		return 0, nil
	}
	tx := db.WithContext(ctx).Model(&EventRow{}).
		Where("app_id = ? AND delivered_at IS NULL AND seq < ?", appID, maxSeq).
		Updates(map[string]any{
			"attempts":        giveUpAttempt,
			"next_attempt_at": nil,
			"last_error":      "app deleted, event abandoned",
		})
	return tx.RowsAffected, tx.Error
}

// dalCountUndelivered 统计「还在重试」的未投递数量（健康检查用）。
//
// 必须排除已放弃的事件（attempts 超过重试上限）：它们永远不会再被投递，
// 但 delivered_at 仍是 NULL。把它们算进积压会让 /healthz 长期显示非零，
// 看起来像出了问题，实际只是排障用的历史记账。
func dalCountUndelivered(ctx context.Context, db *gorm.DB, maxAttempts int) (int64, error) {
	var n int64
	err := db.WithContext(ctx).Model(&EventRow{}).
		Where("delivered_at IS NULL AND attempts <= ?", maxAttempts).
		Count(&n).Error
	return n, err
}
