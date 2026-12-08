// deepapps 是 AI 应用的容器管理器。
//
// 唯一职责：镜像构建、容器启停、健康检查、TTL 与闲置回收、崩溃观测、
// 资源限制、镜像与卷清理、用户网络管理、向 deeptalk 回调事件。
//
// 它**不**负责：用户体系、登录鉴权（除调用方密钥）、计费、审计、对话、前端页面。
// 入口只做一件事：拉起 bootstrap，然后等信号。
package main

import (
	"fmt"
	"os"

	"deepapps/bootstrap"
)

// 由 Makefile / Dockerfile 通过 -ldflags 注入的构建信息。
var (
	version   = "dev"     // 版本号
	commit    = "unknown" // 提交号
	buildTime = "unknown" // 构建时间
)

// main 启动服务并等待退出信号。
func main() {
	fmt.Fprintf(os.Stderr, "deepapps %s (%s, %s)\n", version, commit, buildTime)

	app := bootstrap.New().WithVersion(version)
	if err := app.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "启动失败: %v\n", err)
		os.Exit(1)
	}
	app.Waiting()
}
