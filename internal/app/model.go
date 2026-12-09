package app

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
)

// 应用状态。与 SPEC 2.1 一致，状态流转由 service.go / deploy.go 统一维护。
const (
	StatusStopped  = "stopped"  // 未运行（新建默认 / 被 stop / 自行退出）
	StatusBuilding = "building" // 构建中（含排队）
	StatusStarting = "starting" // 容器已起，健康检查中
	StatusRunning  = "running"  // 运行中，可被反代
	StatusFailed   = "failed"   // 构建失败 / 启动失败 / 崩溃循环
	StatusRecycled = "recycled" // 被 TTL 或闲置回收
)

// 业务错误。控制器按 errors.Is 映射成 HTTP 错误码。
var (
	// ErrNotFound 表示应用不存在或不属于该 owner。
	// 越权一律按「不存在」处理，避免泄漏 app 是否真实存在。
	ErrNotFound = errors.New("app not found")
	// ErrNotRunning 表示应用存在但当前没有运行实例（未启动 / 已停止 / 已回收）。
	ErrNotRunning = errors.New("app not running")
	// ErrInvalidState 表示当前状态不允许该操作。
	ErrInvalidState = errors.New("app state conflict")
	// ErrConflict 表示唯一约束冲突（slug 或同 owner 下的 name）。
	ErrConflict = errors.New("app already exists")
	// ErrImageGone 表示镜像已被保留策略裁剪，只能从源码重建。
	ErrImageGone = errors.New("image gone")
	// ErrContainerGone 表示需要容器但容器不存在。
	ErrContainerGone = errors.New("container gone")
	// ErrQuotaExceeded 表示应用数或构建队列超限。
	ErrQuotaExceeded = errors.New("quota exceeded")
	// ErrBaseImageDenied 表示基础镜像不在白名单或与 kind 不匹配。
	ErrBaseImageDenied = errors.New("base image denied")
	// ErrSourceTooLarge 表示源码体积或条目数超限。
	ErrSourceTooLarge = errors.New("source too large")
	// ErrInvalidArgument 表示参数不合法。
	ErrInvalidArgument = errors.New("invalid argument")
)

// App 是应用表模型。
//
// 状态字段的语义：`status` 是**对调用方可见的生命周期状态**，
// `revision` 是当前（或最近一次）生效的版本号；两者与 builds 表配合表达完整状态机。
type App struct {
	ID            string     `gorm:"column:id;primaryKey;type:text"`                      // app_ + 小写 ULID
	Owner         uint64     `gorm:"column:owner;not null;index"`                         // 属主用户 ID
	Name          string     `gorm:"column:name;type:text;not null"`                      // 展示名
	Slug          string     `gorm:"column:slug;type:text;not null"`                      // 公网 URL 片段，全局唯一
	Kind          string     `gorm:"column:kind;type:text;not null"`                      // static / node / python / go
	Status        string     `gorm:"column:status;type:text;not null"`                    // 见上方常量
	Revision      uint32     `gorm:"column:revision;not null;default:0"`                  // 当前版本号，0 = 尚未上传源码
	Image         string     `gorm:"column:image;type:text;not null;default:''"`          // 当前版本镜像名
	ContainerName string     `gorm:"column:container_name;type:text;not null;default:''"` // 容器名，创建时固定
	Port          int        `gorm:"column:port;not null;default:8080"`                   // 容器内监听端口
	MemoryMB      int64      `gorm:"column:memory_mb;not null"`                           // 内存上限（MB）
	CPU           float64    `gorm:"column:cpu;not null"`                                 // CPU 上限（核）
	TTLSeconds    int        `gorm:"column:ttl_seconds;not null"`                         // TTL 秒数，0 = 不过期
	ExpiresAt     *time.Time `gorm:"column:expires_at"`                                   // 到期时刻，未运行为 NULL
	LastAccessAt  *time.Time `gorm:"column:last_access_at"`                               // 最近观测到活动的时刻
	LastError     string     `gorm:"column:last_error;type:text;not null;default:''"`     // 最近失败原因
	CreatedAt     time.Time  `gorm:"column:created_at;not null"`                          // 创建时间
	UpdatedAt     time.Time  `gorm:"column:updated_at;not null"`                          // 更新时间
}

// TableName 指定表名。
func (App) TableName() string { return "apps" }

// Migrate 建表（仅测试/本地开发；生产走 migrations/0001_init.sql）。
func Migrate(db *gorm.DB) error {
	return db.AutoMigrate(&App{})
}

// Running 判断应用是否处于运行态。
func (a *App) Running() bool { return a != nil && a.Status == StatusRunning }

// dalGetForOwner 按 app_id + owner 查询。
// 用 owner 做条件而不是查出来再比对：少一次判断分支，也天然避免越权泄漏。
func dalGetForOwner(ctx context.Context, db *gorm.DB, id string, owner uint64) (*App, error) {
	var a App
	err := db.WithContext(ctx).Where("id = ? AND owner = ?", id, owner).First(&a).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// dalGetByID 按 app_id 查询（内部用，不做 owner 过滤）。
func dalGetByID(ctx context.Context, db *gorm.DB, id string) (*App, error) {
	var a App
	err := db.WithContext(ctx).Where("id = ?", id).First(&a).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// dalList 按 owner 分页列出，可按状态过滤。
func dalList(ctx context.Context, db *gorm.DB, owner uint64, statuses []string, limit, offset int) ([]App, int64, error) {
	q := db.WithContext(ctx).Model(&App{}).Where("owner = ?", owner)
	if len(statuses) > 0 {
		q = q.Where("status IN ?", statuses)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var list []App
	err := q.Order("created_at DESC").Limit(limit).Offset(offset).Find(&list).Error
	return list, total, err
}

// dalListAll 列出全部应用（对账用）。
func dalListAll(ctx context.Context, db *gorm.DB) ([]App, error) {
	var list []App
	err := db.WithContext(ctx).Order("created_at ASC").Find(&list).Error
	return list, err
}

// dalListRunning 列出运行中的应用（回收与对账用）。
func dalListRunning(ctx context.Context, db *gorm.DB) ([]App, error) {
	var list []App
	err := db.WithContext(ctx).Where("status = ?", StatusRunning).Find(&list).Error
	return list, err
}

// dalListByStatuses 按状态集合列出（对账收敛中间态用）。
func dalListByStatuses(ctx context.Context, db *gorm.DB, statuses []string) ([]App, error) {
	var list []App
	err := db.WithContext(ctx).Where("status IN ?", statuses).Find(&list).Error
	return list, err
}

// dalCreate 插入应用。
func dalCreate(ctx context.Context, db *gorm.DB, a *App) error {
	return db.WithContext(ctx).Create(a).Error
}

// dalUpdate 只更新给定字段。
//
// 刻意不用 Save(整行写回)：并发场景下整行写回会覆盖别人刚更新的列
// （例如对账刚写完 last_access_at，这边一条状态更新就把它冲回旧值）。
func dalUpdate(ctx context.Context, db *gorm.DB, id string, fields map[string]any) error {
	fields["updated_at"] = time.Now().UTC()
	return db.WithContext(ctx).Model(&App{}).Where("id = ?", id).Updates(fields).Error
}

// dalUpdateStatusFrom 条件更新：只有当前状态等于 from 才改，返回是否命中。
// 这是并发安全的状态迁移原语——两个请求同时 start，只有一个能命中。
func dalUpdateStatusFrom(ctx context.Context, db *gorm.DB, id, from, to string, fields map[string]any) (bool, error) {
	if fields == nil {
		fields = map[string]any{}
	}
	fields["status"] = to
	fields["updated_at"] = time.Now().UTC()
	tx := db.WithContext(ctx).Model(&App{}).
		Where("id = ? AND status = ?", id, from).Updates(fields)
	if tx.Error != nil {
		return false, tx.Error
	}
	return tx.RowsAffected > 0, nil
}

// dalDelete 删除应用行。
func dalDelete(ctx context.Context, db *gorm.DB, id string) error {
	return db.WithContext(ctx).Where("id = ?", id).Delete(&App{}).Error
}

// dalCountByOwner 统计某 owner 的应用数（配额）。
func dalCountByOwner(ctx context.Context, db *gorm.DB, owner uint64) (int64, error) {
	var n int64
	err := db.WithContext(ctx).Model(&App{}).Where("owner = ?", owner).Count(&n).Error
	return n, err
}

// dalCountAll 统计全站应用数（总配额）。
func dalCountAll(ctx context.Context, db *gorm.DB) (int64, error) {
	var n int64
	err := db.WithContext(ctx).Model(&App{}).Count(&n).Error
	return n, err
}

// dalFindBySlug 按 slug 查询（生成唯一 slug 与冲突判断用）。
func dalFindBySlug(ctx context.Context, db *gorm.DB, slug string) (*App, error) {
	var a App
	err := db.WithContext(ctx).Where("slug = ?", slug).First(&a).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// dalFindByName 按 owner + name 查询（重名判断用）。
func dalFindByName(ctx context.Context, db *gorm.DB, owner uint64, name string) (*App, error) {
	var a App
	err := db.WithContext(ctx).Where("owner = ? AND name = ?", owner, name).First(&a).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}
