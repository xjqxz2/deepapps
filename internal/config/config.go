// Package config 定义 deepapps 的全部配置项与加载规则。
//
// 加载顺序（后者覆盖前者）：
//  1. 代码内置默认值（Default）
//  2. configs/app.yaml
//  3. configs/app-{env}.yaml（可选）
//  4. DEEPAPPS_* 环境变量
//
// 必填项在启动时校验，失败直接退出——宁可起不来，也不要带着半截配置跑。
// 配置类型放在 internal/config 而不是 bootstrap，是为了让 internal/* 能引用它
// 而不反向依赖组合根（bootstrap）。
package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config 是 deepapps 的根配置。
type Config struct {
	App       AppConfig       `yaml:"app"`       // 进程级：监听地址、密钥、数据目录
	Database  DatabaseConfig  `yaml:"database"`  // SQLite
	Docker    DockerConfig    `yaml:"docker"`    // Docker Engine API
	Build     BuildConfig     `yaml:"build"`     // 构建流水线与并发
	Runtime   RuntimeConfig   `yaml:"runtime"`   // 容器运行时限制与健康检查
	Recycle   RecycleConfig   `yaml:"recycle"`   // TTL 与闲置回收
	Reconcile ReconcileConfig `yaml:"reconcile"` // 对齐
	Event     EventConfig     `yaml:"event"`     // 事件回调
	Quota     QuotaConfig     `yaml:"quota"`     // 配额
	MCP       MCPConfig       `yaml:"mcp"`       // MCP 端点（供 deeptalk 作为 MCP 客户端调用）
	Gateway   GatewayConfig   `yaml:"gateway"`   // 内网路径网关（供 nginx 转发 /apps/<app_id>）
}

// GatewayConfig 是内网路径网关的配置。
//
// 应用容器在每用户网络里、不发布宿主端口，宿主 nginx 够不到它们；
// 由 deepapps 提供 /apps/<app_id> 的路由，nginx 只做 TLS 与一条 location。
type GatewayConfig struct {
	// Enabled 控制是否把 /apps/<app_id> 挂到主服务上。
	// 没有独立监听地址：页面与 API 共用一个端口（对外只有 nginx 一个入口）。
	Enabled bool `yaml:"enabled"`
	// ColdStartTimeoutSec 是「按需冷启动」的最长等待秒数。
	// 应用被 TTL 回收后再被访问时，网关会拉起容器并在此时限内等待；
	// 超时返回 503 app_starting（带 Retry-After），而不是当成故障。
	ColdStartTimeoutSec int `yaml:"cold_start_timeout_sec"`
}

// MCPConfig 是 MCP HTTP 端点的配置。
//
// 这个端点**只给 deeptalk 用**（内部服务间调用），所以默认只监听回环，
// 与命令面 :9823 分开：命令面是给 deeptalk 的后端代码用的普通 REST，
// MCP 是给它的 agent 用的工具接口，两者生命周期与限流策略不同。
type MCPConfig struct {
	Enabled bool   `yaml:"enabled"` // 是否启用，默认 true
	Listen  string `yaml:"listen"`  // 监听地址，默认 127.0.0.1:9824
}

// AppConfig 是进程级配置。
type AppConfig struct {
	Name     string `yaml:"name"`      // 应用名，只用于日志标识
	Env      string `yaml:"env"`       // 运行环境：dev / prod
	Addr     string `yaml:"addr"`      // 命令面监听地址，默认 0.0.0.0:9823
	APIKey   string `yaml:"api_key"`   // 调用方密钥（32 字节随机串）；生产必须由 DEEPAPPS_API_KEY 提供
	Timezone string `yaml:"timezone"`  // 出参时间时区，默认 Asia/Shanghai
	DataDir  string `yaml:"data_dir"`  // 数据根目录：源码、构建日志、SQLite 都在这下面
	LogLevel string `yaml:"log_level"` // 日志级别：debug / info / warn / error
}

// DatabaseConfig 是 SQLite 配置。
type DatabaseConfig struct {
	DSN string `yaml:"dsn"` // 数据库文件路径；相对路径基于 DataDir
}

// DockerConfig 是 Docker Engine 连接配置。
type DockerConfig struct {
	Host              string `yaml:"host"`                // unix:///var/run/docker.sock
	APITimeoutSeconds int    `yaml:"api_timeout_seconds"` // 单次 API 调用超时（长操作会单独放宽）
	NegotiateVersion  bool   `yaml:"negotiate_version"`   // 与 daemon 协商 API 版本
}

// BuildConfig 是构建流水线配置。
type BuildConfig struct {
	GlobalConcurrency   int           `yaml:"global_concurrency"`    // 全局并行构建数，默认 2
	PerOwnerConcurrency int           `yaml:"per_owner_concurrency"` // 单用户并行构建数，默认 1
	QueueSize           int           `yaml:"queue_size"`            // 队列上限，满了返回 quota_exceeded
	Timeout             time.Duration `yaml:"timeout"`               // 单次构建超时
	SourceMaxBytes      int64         `yaml:"source_max_bytes"`      // 源码 tar 上限（默认 40MB）
	UnpackMaxBytes      int64         `yaml:"unpack_max_bytes"`      // 解包总量上限（默认 200MB）
	UnpackMaxFiles      int           `yaml:"unpack_max_files"`      // 解包文件数上限（默认 5000）
	LogTailBytes        int           `yaml:"log_tail_bytes"`        // 构建日志落库上限（默认 16KB）
	LogFileMaxBytes     int64         `yaml:"log_file_max_bytes"`    // 完整构建日志文件上限（默认 1MB）
	Network             string        `yaml:"network"`               // 构建期网络：bridge / none
	GoProxy             string        `yaml:"goproxy"`               // go kind 构建期的模块代理
}

// RuntimeConfig 是容器运行时限制。
type RuntimeConfig struct {
	MemoryMBDefault   int64   `yaml:"memory_mb_default"`   // 默认内存上限
	MemoryMBMin       int64   `yaml:"memory_mb_min"`       // 最小内存
	MemoryMBMax       int64   `yaml:"memory_mb_max"`       // 最大内存
	CPUDefault        float64 `yaml:"cpu_default"`         // 默认 CPU 上限（核）
	CPUMin            float64 `yaml:"cpu_min"`             // 最小 CPU
	CPUMax            float64 `yaml:"cpu_max"`             // 最大 CPU
	PortDefault       int     `yaml:"port_default"`        // 默认容器内端口
	PortMin           int     `yaml:"port_min"`            // 端口下限（非 root 不能绑 <1024）
	PidsLimit         int64   `yaml:"pids_limit"`          // pids 上限，固定 128
	TTLSecondsDefault int     `yaml:"ttl_seconds_default"` // 默认 TTL 秒数
	TTLSecondsMax     int     `yaml:"ttl_seconds_max"`     // TTL 上限（默认 7 天）

	HealthTimeout   time.Duration `yaml:"health_timeout"`    // 健康检查总超时
	HealthInterval  time.Duration `yaml:"health_interval"`   // 健康检查轮询间隔
	HealthPath      string        `yaml:"health_path"`       // 健康检查路径
	StopTimeout     time.Duration `yaml:"stop_timeout"`      // docker stop 宽限
	CrashLoopWindow time.Duration `yaml:"crash_loop_window"` // 崩溃循环统计窗口
	CrashLoopCount  int           `yaml:"crash_loop_count"`  // 窗口内重启次数阈值
}

// RecycleConfig 是回收策略。
type RecycleConfig struct {
	Enabled         bool          `yaml:"enabled"`          // 总开关
	Idle            time.Duration `yaml:"idle"`             // 闲置阈值；0 表示关闭闲置回收
	ScanInterval    time.Duration `yaml:"scan_interval"`    // 扫描周期
	RetainRevisions int           `yaml:"retain_revisions"` // 保留的最近版本数（默认 3）
}

// ReconcileConfig 是对齐配置。
type ReconcileConfig struct {
	Enabled                bool          `yaml:"enabled"`                  // 总开关
	Interval               time.Duration `yaml:"interval"`                 // 周期
	AdoptUnknownContainers bool          `yaml:"adopt_unknown_containers"` // 是否收养带 label 但库里没有的容器
}

// EventConfig 是事件回调配置。
type EventConfig struct {
	Socket       string          `yaml:"socket"`         // deeptalk 监听的 unix socket
	Path         string          `yaml:"path"`           // 回调路径
	Timeout      time.Duration   `yaml:"timeout"`        // 单次投递超时
	RetryDelays  []time.Duration `yaml:"retry_delays"`   // 每次重试前的等待
	QueueSize    int             `yaml:"queue_size"`     // 内存待投递队列上限
	Concurrency  int             `yaml:"concurrency"`    // 不同 app 的并行投递数
	LogTailBytes int             `yaml:"log_tail_bytes"` // detail 中日志尾部上限（默认 4KB）
}

// QuotaConfig 是配额。
type QuotaConfig struct {
	AppsPerOwner int `yaml:"apps_per_owner"` // 单用户应用数上限
	TotalApps    int `yaml:"total_apps"`     // 全局应用数上限
}

// Default 返回内置默认值。
// 这与 SPEC_v1.0.0.md 第 10 节一致；改这里必须同步改文档与 configs/app.yaml。
func Default() *Config {
	return &Config{
		App: AppConfig{
			Name:     "deepapps",
			Env:      "dev",
			Addr:     "0.0.0.0:9823",
			Timezone: "Asia/Shanghai",
			DataDir:  "data",
			LogLevel: "info",
		},
		MCP: MCPConfig{
			Enabled: true,
			Listen:  "127.0.0.1:9824",
		},
		Gateway:  GatewayConfig{Enabled: true},
		Database: DatabaseConfig{DSN: "deepapps.db"},
		Docker: DockerConfig{
			Host:              "unix:///var/run/docker.sock",
			APITimeoutSeconds: 30,
			NegotiateVersion:  true,
		},
		Build: BuildConfig{
			GlobalConcurrency:   2,
			PerOwnerConcurrency: 1,
			QueueSize:           64,
			Timeout:             10 * time.Minute,
			SourceMaxBytes:      40 << 20,  // 40MB
			UnpackMaxBytes:      200 << 20, // 200MB
			UnpackMaxFiles:      5000,
			LogTailBytes:        16 << 10, // 16KB
			LogFileMaxBytes:     1 << 20,  // 1MB
			Network:             "bridge",
			GoProxy:             "https://goproxy.cn,direct",
		},
		Runtime: RuntimeConfig{
			MemoryMBDefault:   128,
			MemoryMBMin:       32,
			MemoryMBMax:       2048,
			CPUDefault:        0.5,
			CPUMin:            0.05,
			CPUMax:            4.0,
			PortDefault:       8080,
			PortMin:           1024,
			PidsLimit:         128,
			TTLSecondsDefault: 86400,  // 1 天：按「最后一次使用」滑动计算
			TTLSecondsMax:     604800, // 7 天
			HealthTimeout:     60 * time.Second,
			HealthInterval:    500 * time.Millisecond,
			HealthPath:        "/",
			StopTimeout:       10 * time.Second,
			CrashLoopWindow:   10 * time.Minute,
			CrashLoopCount:    5,
		},
		Recycle: RecycleConfig{
			Enabled: true,
			// 默认关闭：生命周期由 TTL（按最后一次使用滑动）决定。
			// 开启闲置回收会与它冲突——30 分钟没访问就被回收，1 天的 TTL 就失去意义。
			Idle:            0,
			ScanInterval:    30 * time.Second,
			RetainRevisions: 3,
		},
		Reconcile: ReconcileConfig{
			Enabled:                true,
			Interval:               60 * time.Second,
			AdoptUnknownContainers: true,
		},
		Event: EventConfig{
			Socket:       "/run/dt/internal.sock",
			Path:         "/internal/appd/events",
			Timeout:      5 * time.Second,
			RetryDelays:  []time.Duration{time.Second, 5 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute},
			QueueSize:    256,
			Concurrency:  4,
			LogTailBytes: 4096,
		},
		Quota: QuotaConfig{
			AppsPerOwner: 20,
			TotalApps:    200,
		},
	}
}

// SplitAddrs 把「逗号分隔的监听地址」拆成列表。
//
// 为什么要支持多个：宿主机上既有本机进程（探活、脚本走 127.0.0.1），
// 又有容器要调（走 docker 网桥地址）。绑两个地址比让调用方猜地址简单得多。
func SplitAddrs(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if addr := strings.TrimSpace(part); addr != "" {
			out = append(out, addr)
		}
	}
	return out
}

// isSafeBindAddr 判断地址是否「只绑回环或私有网段」。
//
// 用于 prod：私有网段是为了让同宿主的容器（deeptalk）能直接调用，
// 又不会暴露到公网。0.0.0.0 / :: 这种「所有网卡」一律拒绝。
func isSafeBindAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	host = strings.Trim(host, "[]")
	if host == "" || host == "0.0.0.0" || host == "::" {
		return false // 全网卡
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	return ip.IsPrivate() // 10/8、172.16/12、192.168/16、fc00::/7
}

// isLoopbackAddr 判断监听地址是否只绑回环。
//
// 空 host（如 ":9823"）按「所有网卡」处理，算不安全。
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	switch strings.Trim(host, "[]") {
	case "127.0.0.1", "::1", "localhost":
		return true
	default:
		return false
	}
}

// Load 读取配置文件并应用环境变量覆盖。
// configDir 为空时按 DEEPAPPS_CONFIG_DIR → "configs" 查找；文件不存在时只提示，不报错
// （容器里通常全用环境变量，挂不出配置文件不应该起不来）。
func Load(configDir string) (*Config, error) {
	cfg := Default()

	dir := configDir
	if dir == "" {
		dir = os.Getenv("DEEPAPPS_CONFIG_DIR")
	}
	if dir == "" {
		dir = "configs"
	}

	if err := loadFile(cfg, filepath.Join(dir, "app.yaml"), true); err != nil {
		return nil, err
	}
	// 运行环境相关的覆盖文件：app-{env}.yaml。先读环境名，再读文件，再允许环境变量改。
	if env := firstNonEmpty(os.Getenv("DEEPAPPS_ENV"), cfg.App.Env); env != "" {
		if err := loadFile(cfg, filepath.Join(dir, "app-"+env+".yaml"), false); err != nil {
			return nil, err
		}
	}

	applyEnv(cfg)

	// 相对路径统一基于工作目录解析：容器里工作目录是 /app，本地是仓库根目录。
	if err := cfg.prepare(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// loadFile 解析 yaml 并覆盖到 cfg 上（只覆盖文件里出现的字段）。
// required=true 时文件缺失算错误，否则忽略。
func loadFile(cfg *Config, path string, required bool) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && !required {
			return nil
		}
		if os.IsNotExist(err) {
			return fmt.Errorf("配置文件不存在: %s", path)
		}
		return fmt.Errorf("读取配置 %s: %w", path, err)
	}
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return fmt.Errorf("解析配置 %s: %w", path, err)
	}
	return nil
}

// applyEnv 用环境变量覆盖关键配置项。
// 只用显式列出的变量名：反射式映射在出问题时极难排查，而这些键一共不到 20 个。
func applyEnv(cfg *Config) {
	str := func(key string, dst *string) {
		if v := os.Getenv(key); v != "" {
			*dst = v
		}
	}
	num := func(key string, dst *int) {
		if v := os.Getenv(key); v != "" {
			var n int
			if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
				*dst = n
			}
		}
	}
	i64 := func(key string, dst *int64) {
		if v := os.Getenv(key); v != "" {
			var n int64
			if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
				*dst = n
			}
		}
	}
	dur := func(key string, dst *time.Duration) {
		if v := os.Getenv(key); v != "" {
			if d, err := time.ParseDuration(v); err == nil {
				*dst = d
			}
		}
	}
	boolean := func(key string, dst *bool) {
		if v := os.Getenv(key); v != "" {
			*dst = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
		}
	}

	str("DEEPAPPS_ENV", &cfg.App.Env)
	str("DEEPAPPS_ADDR", &cfg.App.Addr)
	str("DEEPAPPS_API_KEY", &cfg.App.APIKey)
	str("DEEPAPPS_TIMEZONE", &cfg.App.Timezone)
	str("DEEPAPPS_DATA_DIR", &cfg.App.DataDir)
	str("DEEPAPPS_LOG_LEVEL", &cfg.App.LogLevel)

	str("DEEPAPPS_DB", &cfg.Database.DSN)
	str("DEEPAPPS_DOCKER_HOST", &cfg.Docker.Host)

	num("DEEPAPPS_BUILD_GLOBAL_CONCURRENCY", &cfg.Build.GlobalConcurrency)
	num("DEEPAPPS_BUILD_PER_OWNER_CONCURRENCY", &cfg.Build.PerOwnerConcurrency)
	num("DEEPAPPS_BUILD_QUEUE_SIZE", &cfg.Build.QueueSize)
	dur("DEEPAPPS_BUILD_TIMEOUT", &cfg.Build.Timeout)
	i64("DEEPAPPS_BUILD_SOURCE_MAX_BYTES", &cfg.Build.SourceMaxBytes)
	str("DEEPAPPS_BUILD_NETWORK", &cfg.Build.Network)
	str("DEEPAPPS_BUILD_GOPROXY", &cfg.Build.GoProxy)

	i64("DEEPAPPS_RUNTIME_MEMORY_MB_MAX", &cfg.Runtime.MemoryMBMax)
	dur("DEEPAPPS_RUNTIME_HEALTH_TIMEOUT", &cfg.Runtime.HealthTimeout)
	str("DEEPAPPS_RUNTIME_HEALTH_PATH", &cfg.Runtime.HealthPath)

	boolean("DEEPAPPS_MCP_ENABLED", &cfg.MCP.Enabled)
	str("DEEPAPPS_MCP_LISTEN", &cfg.MCP.Listen)
	boolean("DEEPAPPS_GATEWAY_ENABLED", &cfg.Gateway.Enabled)
	num("DEEPAPPS_GATEWAY_COLD_START_TIMEOUT_SEC", &cfg.Gateway.ColdStartTimeoutSec)

	boolean("DEEPAPPS_RECYCLE_ENABLED", &cfg.Recycle.Enabled)
	dur("DEEPAPPS_RECYCLE_IDLE", &cfg.Recycle.Idle)
	num("DEEPAPPS_RECYCLE_RETAIN_REVISIONS", &cfg.Recycle.RetainRevisions)

	boolean("DEEPAPPS_RECONCILE_ENABLED", &cfg.Reconcile.Enabled)
	dur("DEEPAPPS_RECONCILE_INTERVAL", &cfg.Reconcile.Interval)

	str("DEEPAPPS_EVENT_SOCKET", &cfg.Event.Socket)
	str("DEEPAPPS_EVENT_PATH", &cfg.Event.Path)
	dur("DEEPAPPS_EVENT_TIMEOUT", &cfg.Event.Timeout)
	num("DEEPAPPS_EVENT_CONCURRENCY", &cfg.Event.Concurrency)

	num("DEEPAPPS_QUOTA_APPS_PER_OWNER", &cfg.Quota.AppsPerOwner)
	num("DEEPAPPS_QUOTA_TOTAL_APPS", &cfg.Quota.TotalApps)
}

// prepare 规范化路径并做启动校验。
func (c *Config) prepare() error {
	if c.App.DataDir == "" {
		return fmt.Errorf("app.data_dir 不能为空")
	}
	abs, err := filepath.Abs(c.App.DataDir)
	if err != nil {
		return fmt.Errorf("解析 data_dir: %w", err)
	}
	c.App.DataDir = abs

	if !filepath.IsAbs(c.Database.DSN) {
		c.Database.DSN = filepath.Join(c.App.DataDir, c.Database.DSN)
	}

	if err := c.Validate(); err != nil {
		return err
	}
	return nil
}

// Validate 校验必填项与取值范围。启动即失败优于运行期才发现。
func (c *Config) Validate() error {
	if strings.TrimSpace(c.App.APIKey) == "" {
		return fmt.Errorf("app.api_key 未配置（生产请用 DEEPAPPS_API_KEY 注入 32 字节随机密钥）")
	}
	if len(c.App.APIKey) < 16 {
		return fmt.Errorf("app.api_key 太短（至少 16 字符，建议 32 字节随机）")
	}
	if c.App.Addr == "" {
		return fmt.Errorf("app.addr 不能为空")
	}
	if c.App.Env == "prod" {
		// 这个进程持有 docker.sock：监听地址一旦放开到公网，等于把容器管理权限
		// 交给整个互联网。所以生产只允许两类地址：
		//   1. 回环（本机进程调用）；
		//   2. RFC1918 私有网段（容器内调用，例如 deeptalk 通过 docker 网桥访问）。
		// 拒绝 0.0.0.0 / :: 与公网地址——静默回退到 0.0.0.0 是真实发生过的事故。
		for _, addr := range SplitAddrs(c.App.Addr) {
			if !isSafeBindAddr(addr) {
				return fmt.Errorf("app.env=prod 时 app.addr 每项都必须是回环或私有网段地址（%q 不合法）：控制面持有 docker.sock，不允许监听全网卡或公网地址", addr)
			}
		}
		if c.MCP.Enabled {
			for _, addr := range SplitAddrs(c.MCP.Listen) {
				if !isSafeBindAddr(addr) {
					return fmt.Errorf("app.env=prod 时 mcp.listen 每项都必须是回环或私有网段地址（%q 不合法）", addr)
				}
			}
		}
	}
	if _, err := time.LoadLocation(c.timezone()); err != nil {
		return fmt.Errorf("app.timezone 非法: %w", err)
	}
	if strings.TrimSpace(c.Docker.Host) == "" {
		return fmt.Errorf("docker.host 不能为空")
	}
	if c.Build.GlobalConcurrency < 1 {
		return fmt.Errorf("build.global_concurrency 必须 >= 1")
	}
	if c.Build.PerOwnerConcurrency < 1 {
		return fmt.Errorf("build.per_owner_concurrency 必须 >= 1")
	}
	if c.Build.PerOwnerConcurrency > c.Build.GlobalConcurrency {
		return fmt.Errorf("build.per_owner_concurrency(%d) 不能大于 global_concurrency(%d)",
			c.Build.PerOwnerConcurrency, c.Build.GlobalConcurrency)
	}
	if c.Build.QueueSize < 1 {
		return fmt.Errorf("build.queue_size 必须 >= 1")
	}
	if c.Build.SourceMaxBytes <= 0 {
		return fmt.Errorf("build.source_max_bytes 必须 > 0")
	}
	if c.Build.Network != "bridge" && c.Build.Network != "none" {
		return fmt.Errorf("build.network 只能是 bridge 或 none，当前 %q", c.Build.Network)
	}
	if c.Runtime.MemoryMBMin <= 0 || c.Runtime.MemoryMBDefault < c.Runtime.MemoryMBMin || c.Runtime.MemoryMBMax < c.Runtime.MemoryMBDefault {
		return fmt.Errorf("runtime 内存配置区间不合法: min=%d default=%d max=%d",
			c.Runtime.MemoryMBMin, c.Runtime.MemoryMBDefault, c.Runtime.MemoryMBMax)
	}
	if c.Runtime.PidsLimit <= 0 {
		return fmt.Errorf("runtime.pids_limit 必须 > 0")
	}
	if c.Runtime.TTLSecondsMax < c.Runtime.TTLSecondsDefault {
		return fmt.Errorf("runtime.ttl_seconds_max 必须 >= ttl_seconds_default")
	}
	if c.Recycle.RetainRevisions < 1 {
		return fmt.Errorf("recycle.retain_revisions 必须 >= 1")
	}
	if len(c.Event.RetryDelays) == 0 {
		return fmt.Errorf("event.retry_delays 不能为空")
	}
	if c.Event.Concurrency < 1 {
		return fmt.Errorf("event.concurrency 必须 >= 1")
	}
	if c.Quota.AppsPerOwner < 1 || c.Quota.TotalApps < 1 {
		return fmt.Errorf("quota 必须为正数")
	}
	return nil
}

// Location 返回配置时区；非法时回退到 Asia/Shanghai（Validate 已提前拦住非法值）。
func (c *Config) Location() *time.Location {
	loc, err := time.LoadLocation(c.timezone())
	if err != nil {
		loc, _ = time.LoadLocation("Asia/Shanghai")
	}
	return loc
}

// timezone 返回生效的时区名。
func (c *Config) timezone() string {
	if strings.TrimSpace(c.App.Timezone) == "" {
		return "Asia/Shanghai"
	}
	return c.App.Timezone
}

// IsProd 判断是否生产环境：生产下会强制额外的安全检查。
func (c *Config) IsProd() bool {
	return strings.EqualFold(c.App.Env, "prod") || strings.EqualFold(c.App.Env, "production")
}

// DataPath 拼接数据目录下的路径。
func (c *Config) DataPath(elem ...string) string {
	parts := append([]string{c.App.DataDir}, elem...)
	return filepath.Join(parts...)
}

// SourceDir 返回某个修订的源码目录：<data>/src/<app_id>/r<N>/。
// 源码与镜像共用同一个 revision 编号，两者天然对齐。
func (c *Config) SourceDir(appID string, revision uint32) string {
	return c.DataPath("src", appID, fmt.Sprintf("r%d", revision))
}

// SourceRoot 返回某个应用的全部源码根目录：<data>/src/<app_id>/。
func (c *Config) SourceRoot(appID string) string {
	return c.DataPath("src", appID)
}

// BuildLogPath 返回完整构建日志文件路径：<data>/builds/<app_id>/r<N>.log。
func (c *Config) BuildLogPath(appID string, revision uint32) string {
	return c.DataPath("builds", appID, fmt.Sprintf("r%d.log", revision))
}

// firstNonEmpty 返回第一个非空字符串。
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
