// Package model 提供全项目共用的基础能力：ID 生成与时间源。
// 这里刻意不放业务结构体，业务模型统一在 internal/<模块>/model.go。
package model

import (
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
)

// ID 前缀常量。前缀让日志与容器名一眼能看出对象类型，也方便排查。
const (
	PrefixApp   = "app_" // 应用 ID 前缀
	PrefixBuild = "bld_" // 构建 ID 前缀
	PrefixEvent = "evt_" // 事件 ID 前缀
)

// 字符集约定：ULID 的 Crockford Base32 默认输出大写，
// 但 Docker 的镜像名/容器名/卷名不接受大写，因此这里统一转成小写，
// 让 ID 可以直接拼进 deepapps/<app_id>:r<N>、app-<id>、dta-<id>，无需二次转义。
var lowerTable = strings.NewReplacer(
	"A", "a", "B", "b", "C", "c", "D", "d", "E", "e", "F", "f", "G", "g", "H", "h",
	"I", "i", "J", "j", "K", "k", "L", "l", "M", "m", "N", "n", "O", "o", "P", "p",
	"Q", "q", "R", "r", "S", "s", "T", "t", "U", "u", "V", "v", "W", "w", "X", "x",
	"Y", "y", "Z", "z", "0", "0", "1", "1", "2", "2", "3", "3", "4", "4", "5", "5",
	"6", "6", "7", "7", "8", "8", "9", "9",
)

// newULID 生成一个小写 ULID。
// ULID 由 48 位毫秒时间戳 + 80 位随机数组成：同一毫秒内大量生成也不会撞，
// 且字符串序即时间序，便于按创建时间排序。
func newULID() string {
	return lowerTable.Replace(ulid.Make().String())
}

// NewAppID 生成应用 ID（app_ + 小写 ULID）。
func NewAppID() string { return PrefixApp + newULID() }

// NewBuildID 生成构建 ID（bld_ + 小写 ULID）。
func NewBuildID() string { return PrefixBuild + newULID() }

// NewEventID 生成事件 ID（evt_ + 小写 ULID）。
// 事件 ID 全局唯一，deeptalk 用它做幂等去重，因此重试时必须复用同一个 ID。
func NewEventID() string { return PrefixEvent + newULID() }

// ULIDSuffix 去掉 ID 前缀，用于拼容器名/卷名：
// 例 app_01jabc... → 01jabc...，容器名即 app-01jabc...
// 前缀里的下划线在 Docker 名称里不合法，直接拼接会报错，所以必须剥离。
func ULIDSuffix(id string) string {
	if i := strings.IndexByte(id, '_'); i >= 0 && i+1 < len(id) {
		return id[i+1:]
	}
	return id
}

// nowFn 是时间源的唯一出口：生产用 time.Now，测试可以替换成固定时钟，
// 避免依赖 sleep 的脆弱测试（TTL/闲置判定必须能精确构造边界）。
var (
	nowMu sync.RWMutex
	nowFn = func() time.Time { return time.Now().UTC() }
)

// Now 返回当前 UTC 时间。全项目统一从这里取时间，禁止直接 time.Now()：
// 数据库统一存 UTC，出参时再按配置时区格式化。
func Now() time.Time {
	nowMu.RLock()
	fn := nowFn
	nowMu.RUnlock()
	return fn()
}

// SetNowFunc 替换时间源，仅供测试使用；传 nil 恢复默认。
func SetNowFunc(fn func() time.Time) {
	nowMu.Lock()
	defer nowMu.Unlock()
	if fn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
		return
	}
	nowFn = fn
}
