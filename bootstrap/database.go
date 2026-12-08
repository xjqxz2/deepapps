package bootstrap

import (
	"fmt"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"deepapps/internal/config"
	"deepapps/migrations"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// openDatabase 打开 SQLite 并应用 schema。
//
// Pragma 说明：
//   - journal_mode(WAL)：读不阻塞写，控制面（查询）与后台任务（写入）不互相卡；
//   - busy_timeout(5000)：写冲突时等 5s 再报错，而不是立刻 database is locked；
//   - foreign_keys(1)：为将来加外键留好开关（当前 schema 未用外键，靠应用层保持一致）；
//   - synchronous(NORMAL)：WAL 下的常规取舍，掉电只可能丢失最后一个事务。
func openDatabase(logger *slog.Logger, cfg *config.Config) (*gorm.DB, error) {
	dir := filepath.Dir(cfg.Database.DSN)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建数据目录 %s: %w", dir, err)
	}

	dsn := fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)",
		cfg.Database.DSN,
	)

	// GORM 的默认 logger 会把「查不到记录」也打成 WARN——而我们大量用
	// First 做存在性判断（slug 是否被占用等），这类日志纯属噪音。
	// 因此：默认静默；只有 log_level=debug 时才输出 SQL，并显式忽略 record not found。
	gormLogger := gormlogger.Discard
	if strings.EqualFold(cfg.App.LogLevel, "debug") {
		gormLogger = gormlogger.New(log.New(os.Stdout, "", log.LstdFlags), gormlogger.Config{
			SlowThreshold:             200 * time.Millisecond,
			LogLevel:                  gormlogger.Info,
			IgnoreRecordNotFoundError: true,
			Colorful:                  false,
		})
	}

	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: gormLogger,
		// 关闭默认事务包装：我们的多步写操作都自己开事务，
		// 让 GORM 再包一层只会增加 SQLite 的写锁竞争。
		SkipDefaultTransaction: true,
	})
	if err != nil {
		return nil, err
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	// SQLite 在 WAL 下仍只有**一个写者**：多连接并发写会直接报 SQLITE_BUSY。
	// 这个服务是控制面（每秒几条请求），单连接串行化完全够用，
	// 而且能从根上消掉「读事务升级为写事务时锁冲突」这类偶发错误。
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	if err := applySchema(db); err != nil {
		return nil, err
	}

	logger.Info("数据库就绪", "dsn", cfg.Database.DSN)
	return db, nil
}

// applySchema 执行内嵌的建表语句。
//
// 逐条执行而不是整段 Exec：SQLite 驱动对「一次多语句」的支持依赖具体实现，
// 逐条执行在各环境下行为一致，出错时也能定位到具体语句。
func applySchema(db *gorm.DB) error {
	for _, stmt := range splitSQL(migrations.Schema0001) {
		if err := db.Exec(stmt).Error; err != nil {
			return fmt.Errorf("执行 schema 失败（%s）: %w", firstLine(stmt), err)
		}
	}
	return nil
}

// splitSQL 按分号切分 SQL 语句，跳过空语句与纯注释。
func splitSQL(script string) []string {
	var out []string
	var buf strings.Builder
	for _, line := range strings.Split(script, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") {
			continue // 注释行不参与切分，避免注释里的分号造成误切
		}
		buf.WriteString(line)
		buf.WriteString("\n")
		if strings.HasSuffix(trimmed, ";") {
			stmt := strings.TrimSpace(buf.String())
			if stmt != "" && stmt != ";" {
				out = append(out, stmt)
			}
			buf.Reset()
		}
	}
	if rest := strings.TrimSpace(buf.String()); rest != "" {
		out = append(out, rest)
	}
	return out
}

// firstLine 取语句首行，用于错误提示。
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i > 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}
