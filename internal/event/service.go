// Package event 实现「事件 outbox + 回调投递」。
//
// 设计要点（都来自 SPEC 第 4 节）：
//  1. 先落库再投递：事件在业务事务提交前后写入 events 表，进程崩溃也能续投；
//  2. 投递是通知不是事务：失败只重试与记日志，绝不影响部署结果；
//  3. seq 每 app 单调递增，靠事务内 MAX+1 + 唯一索引兜底；
//  4. 同一 app 严格按 seq 串行投递，不同 app 并行。
package event

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"deepapps/internal/config"
	"deepapps/internal/model"

	"gorm.io/gorm"
)

// Service 负责事件的入库（outbox）与唤醒投递。
type Service struct {
	db         *gorm.DB       // 数据库句柄
	cfg        *config.Config // 全局配置（时区、日志尾部上限）
	dispatcher *Dispatcher    // 投递器；Publish 只负责唤醒它
	logger     *slog.Logger   // 日志
}

// NewService 创建事件服务。
func NewService(db *gorm.DB, cfg *config.Config, dispatcher *Dispatcher, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{db: db, cfg: cfg, dispatcher: dispatcher, logger: logger}
}

// PublishRequest 描述一条待发布事件。
type PublishRequest struct {
	AppID     string        // 应用 ID
	Owner     uint64        // 属主用户 ID
	Revision  uint32        // 关联版本号
	Type      string        // 事件类型
	Container *ContainerRef // 容器引用，可为 nil（build.* 事件）
	Detail    any           // 详情结构体
}

// Publish 把事件写入 outbox 并唤醒投递协程。
//
// 它**不等待投递结果**：投递失败不会让部署回滚，也不会返回给调用方。
// 唯一会返回的错误是写库失败（事件没进 outbox），调用方应记 ERROR 但继续部署——
// 部署结果优先于通知。
func (s *Service) Publish(ctx context.Context, req PublishRequest) error {
	if req.AppID == "" || req.Type == "" {
		return fmt.Errorf("事件缺少 app_id 或 type")
	}

	detailJSON, err := json.Marshal(req.Detail)
	if err != nil {
		return fmt.Errorf("序列化事件详情: %w", err)
	}

	// seq 与 payload 必须在同一事务里确定：payload 里含 seq，先取号再序列化。
	// 并发发布时唯一索引会冲突，重试几次即可（SQLite 单写者，冲突概率很低）。
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		lastErr = s.insertOne(ctx, req, detailJSON)
		if lastErr == nil {
			if s.dispatcher != nil {
				s.dispatcher.Notify()
			}
			return nil
		}
		// 唯一索引冲突（并发取号）与 SQLite 忙（并发写）都值得重试；
		// 其它错误（例如表不存在）重试没有意义，直接返回。
		if !isUniqueViolation(lastErr) && !isBusy(lastErr) {
			return lastErr
		}
		if isBusy(lastErr) {
			// 退避一小会儿再试，给持有写锁的事务让路。
			time.Sleep(time.Duration(attempt+1) * 20 * time.Millisecond)
		}
	}
	return fmt.Errorf("分配事件序号失败: %w", lastErr)
}

// insertOne 在一个事务里取号、拼 envelope 并写入。
func (s *Service) insertOne(ctx context.Context, req PublishRequest, detailJSON []byte) error {
	tx := s.db.WithContext(ctx).Begin()
	if tx.Error != nil {
		return tx.Error
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
			panic(r)
		}
	}()

	seq, err := dalNextSeq(ctx, tx, req.AppID)
	if err != nil {
		tx.Rollback()
		return fmt.Errorf("取事件序号: %w", err)
	}

	now := model.Now()
	env := Envelope{
		EventID:   model.NewEventID(),
		Seq:       seq,
		Type:      req.Type,
		AppID:     req.AppID,
		Owner:     req.Owner,
		Revision:  req.Revision,
		At:        FormatTime(now, s.cfg.Location()),
		Container: req.Container,
		// Detail 先用 RawMessage 塞进去，避免两次序列化。
		Detail: json.RawMessage(detailJSON),
	}
	payload, err := json.Marshal(env)
	if err != nil {
		tx.Rollback()
		return fmt.Errorf("序列化事件: %w", err)
	}

	row := &EventRow{
		ID:        env.EventID,
		AppID:     req.AppID,
		Seq:       seq,
		Type:      req.Type,
		Payload:   string(payload),
		Attempts:  0,
		CreatedAt: now,
	}
	if err := dalInsertEvent(ctx, tx, row); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit().Error
}

// AbandonPendingExceptLast 在应用被删除时调用：把除最后一条以外的未投递事件
// 直接标记为放弃，避免它们继续重试占着同 app 的串行通道。
//
// 最后一条保留的是 app.deleted——它才是 deeptalk 真正需要的那条。
func (s *Service) AbandonPendingExceptLast(ctx context.Context, appID string) (int64, error) {
	// 放弃值取「重试上限+1」，与 dispatcher 的判定口径一致（attempts <= max 才投递）。
	giveUp := len(s.cfg.Event.RetryDelays) + 1
	return dalAbandonBeforeLast(ctx, s.db, appID, giveUp)
}

// Undelivered 统计仍在重试中的事件数，用于 /healthz。
// 已放弃的事件不计入——它们不会再投递，算进去只会制造假告警。
func (s *Service) Undelivered(ctx context.Context) (int64, error) {
	return dalCountUndelivered(ctx, s.db, len(s.cfg.Event.RetryDelays))
}

// isBusy 判断是否 SQLite 写锁冲突（SQLITE_BUSY）。
func isBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "sqlite_busy")
}

// isUniqueViolation 判断是否唯一索引冲突。
// 不 import 具体驱动错误类型，按错误文本判断即可（glebarez/sqlite 会带 UNIQUE constraint failed）。
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "constraint failed")
}
