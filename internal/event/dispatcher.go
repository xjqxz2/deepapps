package event

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"deepapps/internal/config"
	"deepapps/internal/model"

	"gorm.io/gorm"
)

// Dispatcher 负责把 outbox 里的事件投递给 deeptalk。
//
// 投递顺序：同一 app 只投「序号最小的未投递事件」，前一条成功前不发下一条，
// 因此 deeptalk 收到的事件严格按 seq 递增；不同 app 并行（默认 4 路）。
// 代价是某条事件重试期间同 app 后续事件会等待——这是显式取舍：宁可晚到，不要乱序。
type Dispatcher struct {
	db     *gorm.DB       // 数据库
	cfg    *config.Config // 配置（socket 路径、重试间隔、并发）
	client *http.Client   // 走 unix socket 的 HTTP 客户端
	logger *slog.Logger   // 日志

	wake chan struct{} // 有新事件/有事件完成时唤醒

	// maxAttempts 是「重试次数上限」：attempts 超过它就不再投递。
	// 配置里给了 5 个退避间隔，因此上限取 5，总尝试次数 = 1 次初始 + 5 次重试。
	maxAttempts int
	// idleInterval 是没有事件时的巡检间隔，兜底处理「next_attempt_at 到期」。
	idleInterval time.Duration
	// now 是时间源，测试可替换。
	now func() time.Time
}

// NewDispatcher 创建投递器。
func NewDispatcher(db *gorm.DB, cfg *config.Config, client *http.Client, logger *slog.Logger) *Dispatcher {
	if logger == nil {
		logger = slog.Default()
	}
	return &Dispatcher{
		db:           db,
		cfg:          cfg,
		client:       client,
		logger:       logger,
		wake:         make(chan struct{}, 1),
		maxAttempts:  len(cfg.Event.RetryDelays),
		idleInterval: 5 * time.Second,
		now:          model.Now,
	}
}

// Notify 非阻塞唤醒投递循环。
// 用带缓冲 1 的 channel：连续 N 次 Publish 只会触发一次投递，不会堆积。
func (d *Dispatcher) Notify() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Run 启动投递循环，ctx 取消后退出。
// 返回 nil 而不是 ctx.Err()，便于 bootstrap 统一处理关闭。
func (d *Dispatcher) Run(ctx context.Context) error {
	ticker := time.NewTicker(d.idleInterval)
	defer ticker.Stop()

	for {
		// 每轮先把到期的都处理掉，再等唤醒或超时。
		d.deliverDue(ctx)

		select {
		case <-ctx.Done():
			return nil
		case <-d.wake:
		case <-ticker.C:
		}
	}
}

// deliverDue 投递一轮「到达可投递时间」的事件，返回 (成功, 失败) 条数。
// 导出给测试使用（同包内测试也会直接调它）。
func (d *Dispatcher) deliverDue(ctx context.Context) (int, int) {
	apps, err := dalPendingApps(ctx, d.db, d.maxAttempts)
	if err != nil {
		d.logger.Error("查询待投递事件失败", "err", err)
		return 0, 0
	}
	if len(apps) == 0 {
		return 0, 0
	}

	concurrency := d.cfg.Event.Concurrency
	if concurrency < 1 {
		concurrency = 1
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var okCount, failCount int

	for _, appID := range apps {
		appID := appID
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			row, err := dalFirstPending(ctx, d.db, appID, d.maxAttempts)
			if err != nil {
				d.logger.Error("查询待投递事件失败", "app_id", appID, "err", err)
				return
			}
			if row == nil {
				return
			}
			// 还在退避窗口内就跳过，等下一次巡检。
			if row.NextAttemptAt != nil && row.NextAttemptAt.After(d.now()) {
				return
			}

			delivered, err := d.deliverOne(ctx, row)
			mu.Lock()
			if delivered {
				okCount++
			} else {
				failCount++
			}
			mu.Unlock()
			if err != nil {
				d.logger.Warn("事件投递失败", "event_id", row.ID, "seq", row.Seq,
					"type", row.Type, "attempts", row.Attempts+1, "err", err)
			}
		}()
	}
	wg.Wait()
	return okCount, failCount
}

// deliverOne 投递单条事件；返回是否成功。
func (d *Dispatcher) deliverOne(ctx context.Context, row *EventRow) (bool, error) {
	attempt := row.Attempts + 1
	url := "http://unix" + d.cfg.Event.Path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte(row.Payload)))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Deepapps-Event-Id", row.ID)
	req.Header.Set("X-Deepapps-Seq", strconv.FormatInt(row.Seq, 10))
	req.Header.Set("X-Deepapps-Attempt", strconv.Itoa(attempt))

	resp, err := d.client.Do(req)
	if err != nil {
		d.recordFailure(ctx, row, attempt, err.Error())
		return false, err
	}
	defer func() {
		// 必须读完并关闭，否则连接不会复用，投递一多就漏 fd。
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := dalMarkDelivered(ctx, d.db, row.ID, d.now()); err != nil {
			// 投递成功但标记失败：下一轮会重复投递，deeptalk 按 event_id 去重，可接受。
			return false, fmt.Errorf("标记投递成功: %w", err)
		}
		// 立刻唤醒：同 app 的下一条事件现在可以发了。
		d.Notify()
		return true, nil
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	reason := fmt.Sprintf("HTTP %d: %s", resp.StatusCode, string(bytes.TrimSpace(body)))
	d.recordFailure(ctx, row, attempt, reason)
	return false, fmt.Errorf("%s", reason)
}

// recordFailure 记录一次失败：更新 attempts 与下次重试时间；超过上限则记日志放弃。
func (d *Dispatcher) recordFailure(ctx context.Context, row *EventRow, attempt int, reason string) {
	if attempt > d.maxAttempts {
		// 放弃：把 attempts 抬高到上限之外，查询条件 attempts <= maxAttempts 会自动排除它。
		if err := dalMarkAttempt(ctx, d.db, row.ID, attempt, nil, reason); err != nil {
			d.logger.Error("记录事件放弃失败", "event_id", row.ID, "err", err)
		}
		d.logger.Error("事件投递最终失败，放弃",
			"event_id", row.ID, "seq", row.Seq, "type", row.Type, "app_id", row.AppID, "err", reason)
		// 放弃也要唤醒：同一 app 的下一条事件现在才允许投递，
		// 否则要等下一个 5s 巡检才开始，队列排空会慢一个数量级。
		d.Notify()
		return
	}

	// 退避表索引：第 1 次失败用 delays[0]，第 5 次用 delays[4]。
	idx := attempt - 1
	if idx >= len(d.cfg.Event.RetryDelays) {
		idx = len(d.cfg.Event.RetryDelays) - 1
	}
	next := d.now().Add(d.cfg.Event.RetryDelays[idx])
	if err := dalMarkAttempt(ctx, d.db, row.ID, attempt, &next, reason); err != nil {
		d.logger.Error("记录事件重试失败", "event_id", row.ID, "err", err)
	}
}
