// Package testutil 提供单测共用的小工具：临时数据库与测试配置。
//
// 只被 _test.go 引用；单独成包是因为多个包都要用同一套建库逻辑，复制会漂移。
package testutil

import (
	"strings"
	"testing"
	"time"

	"deepapps/internal/config"
	"deepapps/migrations"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// NewDB 创建一个临时 SQLite 数据库并应用**正式** schema。
//
// 用 migrations 里的 SQL 而不是 AutoMigrate：单测要能发现
// 「代码字段名与迁移脚本不一致」这类问题，AutoMigrate 会把它藏起来。
func NewDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := "file:" + t.TempDir() + "/test.db?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger:                 gormlogger.Discard,
		SkipDefaultTransaction: true,
	})
	if err != nil {
		t.Fatalf("打开测试数据库: %v", err)
	}
	for _, stmt := range SplitSQL(migrations.Schema0001) {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("应用 schema 失败: %v\n%s", err, stmt)
		}
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("取 sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// NewConfig 返回测试配置：默认值 + 毫秒级健康检查超时。
func NewConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.App.APIKey = "test-key-0123456789abcdef"
	cfg.App.DataDir = t.TempDir()
	cfg.Database.DSN = cfg.App.DataDir + "/test.db"
	// 单测不该等 60 秒：失败路径也要快速收敛。
	cfg.Runtime.HealthTimeout = 2 * time.Second
	cfg.Runtime.HealthInterval = 10 * time.Millisecond
	if err := cfg.Validate(); err != nil {
		t.Fatalf("测试配置非法: %v", err)
	}
	return cfg
}

// SplitSQL 按「行尾分号」切分 SQL，跳过注释行。
// 与 bootstrap 里的实现保持同一口径：注释里的分号不参与切分。
func SplitSQL(script string) []string {
	var out []string
	var buf strings.Builder
	for _, line := range strings.Split(script, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") {
			continue
		}
		buf.WriteString(line)
		buf.WriteString("\n")
		if strings.HasSuffix(trimmed, ";") {
			stmt := strings.TrimSpace(buf.String())
			if len(stmt) > 1 {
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
