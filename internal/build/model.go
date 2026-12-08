package build

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
)

// 版本（revision）状态。一个 revision = 一份源码目录 + 一个镜像 tag，两者编号一致。
const (
	RevisionSubmitted  = "submitted"  // 源码已上传，等待构建
	RevisionBuilding   = "building"   // 构建中
	RevisionBuilt      = "built"      // 构建成功，镜像可用，未运行
	RevisionRunning    = "running"    // 当前运行中（每 app 至多一个）
	RevisionFailed     = "failed"     // 构建失败 / 启动失败
	RevisionSuperseded = "superseded" // 曾被运行，已被更新的版本取代
)

// 业务错误。
var (
	// ErrNotFound 表示构建记录不存在。
	ErrNotFound = errors.New("build not found")
	// ErrNoPending 表示没有可构建的版本（从未上传源码，或该版本已构建完成）。
	ErrNoPending = errors.New("no pending revision")
	// ErrQueueFull 表示构建队列已满。
	ErrQueueFull = errors.New("build queue full")
)

// Build 是构建表（= revision 表）的模型。
type Build struct {
	ID          string     `gorm:"column:id;primaryKey;type:text"`                // bld_ + ULID
	AppID       string     `gorm:"column:app_id;type:text;not null;index"`        // 所属应用
	Revision    uint32     `gorm:"column:revision;not null"`                      // 版本号，同 app 内从 1 递增
	Status      string     `gorm:"column:status;type:text;not null"`              // 见上方常量
	Image       string     `gorm:"column:image;type:text;not null;default:''"`    // 镜像名
	SourceBytes int64      `gorm:"column:source_bytes;not null;default:0"`        // 源码字节数
	LogTail     string     `gorm:"column:log_tail;type:text;not null;default:''"` // 构建日志尾部（≤16KB）
	Error       string     `gorm:"column:error;type:text;not null;default:''"`    // 失败原因
	StartedAt   *time.Time `gorm:"column:started_at"`                             // 开始构建时刻
	FinishedAt  *time.Time `gorm:"column:finished_at"`                            // 结束时刻
	CreatedAt   time.Time  `gorm:"column:created_at;not null"`                    // 上传源码时刻
	UpdatedAt   time.Time  `gorm:"column:updated_at;not null"`                    // 更新时间
}

// TableName 指定表名。
func (Build) TableName() string { return "builds" }

// Migrate 建表（仅测试/本地开发；生产走 migrations/0001_init.sql）。
func Migrate(db *gorm.DB) error {
	return db.AutoMigrate(&Build{})
}

// dalNextRevision 取该 app 的下一个版本号。
// 必须在事务里调用，配合 UNIQUE(app_id, revision) 兜底并发冲突。
func dalNextRevision(ctx context.Context, tx *gorm.DB, appID string) (uint32, error) {
	var maxRev uint32
	row := tx.WithContext(ctx).Raw(
		"SELECT COALESCE(MAX(revision), 0) FROM builds WHERE app_id = ?", appID).Row()
	if err := row.Scan(&maxRev); err != nil {
		return 0, err
	}
	return maxRev + 1, nil
}

// dalCreateBuild 插入一行构建记录。
func dalCreateBuild(ctx context.Context, db *gorm.DB, b *Build) error {
	return db.WithContext(ctx).Create(b).Error
}

// dalGetBuild 按 app + build id 查询。
func dalGetBuild(ctx context.Context, db *gorm.DB, appID, buildID string) (*Build, error) {
	var b Build
	err := db.WithContext(ctx).Where("app_id = ? AND id = ?", appID, buildID).First(&b).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// dalGetByRevision 按 app + revision 查询。
func dalGetByRevision(ctx context.Context, db *gorm.DB, appID string, revision uint32) (*Build, error) {
	var b Build
	err := db.WithContext(ctx).Where("app_id = ? AND revision = ?", appID, revision).First(&b).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// dalListBuilds 列出某 app 的全部版本，按版本号倒序（最新在前）。
func dalListBuilds(ctx context.Context, db *gorm.DB, appID string) ([]Build, error) {
	var list []Build
	err := db.WithContext(ctx).Where("app_id = ?", appID).
		Order("revision DESC").Find(&list).Error
	return list, err
}

// dalLatestPending 取最新的可构建版本（submitted 或 failed）。
// failed 也算可构建，这样「构建失败后不带参数重试」能直接重跑同一个版本，不必重新上传源码。
func dalLatestPending(ctx context.Context, db *gorm.DB, appID string) (*Build, error) {
	var b Build
	err := db.WithContext(ctx).
		Where("app_id = ? AND status IN ?", appID, []string{RevisionSubmitted, RevisionFailed}).
		Order("revision DESC").First(&b).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// dalClaim 把版本从「待构建」抢占为「构建中」。
// 用条件更新而不是「先读后写」：并发请求同一版本时只有一个能抢到，另一个直接跳过。
func dalClaim(ctx context.Context, db *gorm.DB, buildID string) (bool, error) {
	tx := db.WithContext(ctx).Model(&Build{}).
		Where("id = ? AND status IN ?", buildID, []string{RevisionSubmitted, RevisionFailed}).
		Updates(map[string]any{
			"status":     RevisionBuilding,
			"started_at": time.Now().UTC(),
			"updated_at": time.Now().UTC(),
		})
	if tx.Error != nil {
		return false, tx.Error
	}
	return tx.RowsAffected > 0, nil
}

// dalFinish 写入构建结果。
func dalFinish(ctx context.Context, db *gorm.DB, buildID, status, image, logTail, errMsg string) error {
	now := time.Now().UTC()
	return db.WithContext(ctx).Model(&Build{}).Where("id = ?", buildID).
		Updates(map[string]any{
			"status":      status,
			"image":       image,
			"log_tail":    logTail,
			"error":       errMsg,
			"finished_at": now,
			"updated_at":  now,
		}).Error
}

// dalMarkRunning 把某个版本设为运行中，并把同 app 其它运行中的版本标记为已取代。
// 在事务里做，保证「至多一个 running」这条不变式。
func dalMarkRunning(ctx context.Context, db *gorm.DB, appID string, revision uint32) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		if err := tx.Model(&Build{}).
			Where("app_id = ? AND status = ? AND revision <> ?", appID, RevisionRunning, revision).
			Updates(map[string]any{"status": RevisionSuperseded, "updated_at": now}).Error; err != nil {
			return err
		}
		return tx.Model(&Build{}).
			Where("app_id = ? AND revision = ?", appID, revision).
			Updates(map[string]any{"status": RevisionRunning, "updated_at": now}).Error
	})
}

// dalMarkStatus 把某版本改成指定状态（stop 后 running→built、启动失败→failed 等）。
func dalMarkStatus(ctx context.Context, db *gorm.DB, appID string, revision uint32, status, errMsg string) error {
	updates := map[string]any{"status": status, "updated_at": time.Now().UTC()}
	if errMsg != "" {
		updates["error"] = errMsg
	}
	return db.WithContext(ctx).Model(&Build{}).
		Where("app_id = ? AND revision = ?", appID, revision).
		Updates(updates).Error
}

// dalInterruptBuilding 把遗留的 building 收敛为 failed（进程重启后调用）。
// 返回被修正的行数。
func dalInterruptBuilding(ctx context.Context, db *gorm.DB, reason string) (int64, error) {
	now := time.Now().UTC()
	tx := db.WithContext(ctx).Model(&Build{}).
		Where("status = ?", RevisionBuilding).
		Updates(map[string]any{
			"status":      RevisionFailed,
			"error":       reason,
			"finished_at": now,
			"updated_at":  now,
		})
	return tx.RowsAffected, tx.Error
}
