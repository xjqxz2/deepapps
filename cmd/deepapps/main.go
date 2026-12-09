// deepapps 是 AI 应用的容器管理器。
//
// 唯一职责：镜像构建、容器启停、健康检查、TTL 与闲置回收、崩溃观测、
// 资源限制、镜像与卷清理、用户网络管理、向 deeptalk 回调事件。
//
// 它**不**负责：用户体系、登录鉴权（除调用方密钥）、计费、审计、对话、前端页面。
// 入口只做一件事：拉起 bootstrap，然后等信号。
package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"deepapps/bootstrap"
	"deepapps/internal/mcp"
)

// 由 Makefile / Dockerfile 通过 -ldflags 注入的构建信息。
var (
	version   = "dev"     // 版本号
	commit    = "unknown" // 提交号
	buildTime = "unknown" // 构建时间
)

// main 启动服务并等待退出信号。
//
// 子命令：
//
//	deepapps          启动控制面服务
//	deepapps mcp      以 stdio MCP server 运行（供 agent / 编辑器直接调用）
func main() {
	fmt.Fprintf(os.Stderr, "deepapps %s (%s, %s)\n", version, commit, buildTime)

	// 子命令必须最先分流：MCP 走 stdio，绝不能有任何内容写进 stdout 污染协议流。
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		if err := runMCP(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "mcp 退出: %v\n", err)
			os.Exit(1)
		}
		return
	}

	app := bootstrap.New().WithVersion(version)
	if err := app.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
		os.Exit(1)
	}
	app.Waiting()
}

// runMCP 以 stdio MCP server 运行。
//
// 配置全部来自环境变量（MCP 客户端通常只能用 env 传参）：
//
//	DEEPAPPS_BASE_URL  控制面地址，默认 http://127.0.0.1:9823
//	DEEPAPPS_API_KEY   调用方密钥（必填）
//	DEEPAPPS_OWNER     绑定用户 ID（必填，避免跨用户操作）
//
// 也支持 `deepapps mcp --owner 42` 覆盖 owner，便于本地调试。
func runMCP(args []string) error {
	baseURL := os.Getenv("DEEPAPPS_BASE_URL")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:9823"
	}

	var owner uint64
	if raw := os.Getenv("DEEPAPPS_OWNER"); raw != "" {
		parsed, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			return fmt.Errorf("DEEPAPPS_OWNER 不是合法整数: %q", raw)
		}
		owner = parsed
	}
	// 命令行覆盖优先（本地调试用，生产走环境变量）。
	for i := 0; i < len(args); i++ {
		if args[i] == "--owner" && i+1 < len(args) {
			if parsed, err := strconv.ParseUint(args[i+1], 10, 64); err == nil {
				owner = parsed
			}
		}
		if strings.HasPrefix(args[i], "--owner=") {
			if parsed, err := strconv.ParseUint(strings.TrimPrefix(args[i], "--owner="), 10, 64); err == nil {
				owner = parsed
			}
		}
	}

	return mcp.Run(context.Background(), mcp.ServerConfig{
		Version: version,
		ClientConfig: mcp.ClientConfig{
			BaseURL: baseURL,
			APIKey:  os.Getenv("DEEPAPPS_API_KEY"),
			Owner:   owner,
		},
	})
}
