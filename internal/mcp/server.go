package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// serverInstructions 写进 MCP 初始化结果，给模型一份「怎么用」的短说明。
//
// 这段文字比工具描述更容易被模型完整读到，因此把**顺序**和**禁忌**放这里：
// 顺序错（比如没传源码就部署）是最常见的失败原因。
const serverInstructions = `你是 deepapps 的运维助手。deepapps 负责把「AI 写出来的代码」变成可访问的容器应用。
能力边界：只能操作当前归属用户（owner）的应用；不能访问用户体系、计费、对话。

典型流程（严格按顺序）：
1. app_create 建应用记录（选 kind：static / node / python / go）；
2. app_put_files 把源码文件一次性传上去（它会返回 revision 号）；
3. app_deploy 触发部署并等待结果（默认 wait=true，会告诉你是否真的跑起来了）；
4. app_get 拿 container.ip 与 container.port，把「应用已就绪」告诉用户；
5. 需要排障时用 app_logs（容器标准输出）或 app_build_status（构建日志尾部）。
6. **应用不只是页面**：它暴露的接口可以用 app_request 直接调用（传参 → 拿返回值 → 继续推理）。
   比如应用有个 POST /api/sum，就 app_request(app_id, method=POST, path=/api/sum, body='{"a":1,"b":2}')。
   先 app_get 看 container.port，再确认应用实际暴露了哪些路径（看 app_logs 或源码）。

规则：
- 部署之后一定要看返回值里的 status：只有 running 才算成功；failed 时把 last_error 原样转述给用户，不要自己编原因。
- 回滚（app_rollback）用历史镜像，秒级；如果返回 image_gone，说明该版本镜像已被保留策略清理，只能改源码后重新部署。
- 删除（app_delete）不可恢复，必须由用户明确要求后再调用，并且要带 confirm=true。
- 不要臆造 app_id；不确定就先 app_list。
- 只有 static 类型必须包含 index.html；node 需要 package.json；python 需要 requirements.txt 或 app.py；go 需要 go.mod。`

// ServerConfig 是 MCP server 的运行配置。
type ServerConfig struct {
	// ClientConfig 决定连哪个控制面、以谁的身份。
	ClientConfig
	// Version 是自报版本，跟随二进制构建版本（main 注入）。
	// 写死常量会出现「二进制 v1.1.3、MCP 自报 1.1.0」这种对不上的情况，排障时很误导。
	Version string
	// Logger 用于诊断（stdio 传输下日志只能写 stderr，不能污染 stdout 的协议流）。
	Logger *slog.Logger
}

// Server 持有客户端与日志，供各工具共享。
type Server struct {
	client *Client
	logger *slog.Logger
}

// Run 启动 stdio MCP server，直到 ctx 取消或 stdin 关闭。
//
// 注意：stdio 传输下 **stdout 是协议通道**，任何调试输出都必须走 stderr，
// 否则会出现「客户端解析不了 JSON-RPC」这种极难定位的问题。
func Run(ctx context.Context, cfg ServerConfig) error {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return fmt.Errorf("缺少 DEEPAPPS_API_KEY：MCP server 需要用它访问控制面")
	}
	if cfg.Owner == 0 {
		return fmt.Errorf("缺少 DEEPAPPS_OWNER：MCP server 必须绑定一个用户，避免跨用户操作")
	}

	client := NewClient(cfg.ClientConfig)
	s := &Server{client: client, logger: logger}

	// 启动时探一次活，但**不**阻塞启动：控制面可能刚重启，
	// 让模型在后面调用工具时看到真实错误，比启动就退出更有用。
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	if err := client.Probe(probeCtx); err != nil {
		logger.Warn("控制面暂不可达，工具调用会返回错误", "base_url", cfg.BaseURL, "err", err)
	} else {
		logger.Info("已连接控制面", "base_url", cfg.BaseURL, "owner", cfg.Owner)
	}
	cancel()

	implVersion := cfg.Version
	if implVersion == "" {
		implVersion = "dev"
	}
	server := mcpsdk.NewServer(&mcpsdk.Implementation{
		Name:    "deepapps",
		Version: implVersion,
	}, &mcpsdk.ServerOptions{Instructions: serverInstructions})

	s.registerTools(server)

	logger.Info("deepapps MCP server 已启动（stdio）")
	return server.Run(ctx, &mcpsdk.StdioTransport{})
}

// jsonResult 把任意值序列化成 JSON 文本结果。
// SetEscapeHTML(false) 是为了让中文与 URL 里的 & 保持可读。
func jsonResult(value any) *mcpsdk.CallToolResult {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return errResult(err)
	}
	data := bytes.TrimRight(buf.Bytes(), "\n")
	return &mcpsdk.CallToolResult{
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: string(data)}},
	}
}

// errResult 把错误转成**模型可读**的文本，而不是协议级错误。
//
// 用 IsError 而不是返回 error：协议错误会让客户端直接断开或反复重试，
// 而模型需要的是「这次调用失败、原因是 X、你可以改参数再试」。
func errResult(err error) *mcpsdk.CallToolResult {
	var apiErr *APIError
	if errorsAs(err, &apiErr) {
		// 带 code 的错误要把 code 显式写出来：模型据此判断是否可重试。
		text := fmt.Sprintf("失败：%s\n错误码：%s", apiErr.Msg, apiErr.Code)
		switch apiErr.Code {
		case "image_gone":
			text += "\n提示：该版本镜像已被保留策略清理，只能上传新源码后重新部署。"
		case "invalid_state":
			text += "\n提示：应用当前状态不允许该操作，先 app_get 看 status，再决定先 stop 还是等构建结束。"
		case "quota_exceeded":
			text += "\n提示：配额或构建队列已满，先删除不用的应用或稍后重试。"
		case "docker_unavailable":
			text += "\n提示：Docker 守护进程不可达，可稍后重试；持续失败请让运维检查 daemon。"
		}
		return &mcpsdk.CallToolResult{
			IsError: true,
			Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: text}},
		}
	}
	return &mcpsdk.CallToolResult{
		IsError: true,
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: fmt.Sprintf("失败：%v", err)}},
	}
}

// errorsAs 是 errors.As 的小封装（避免为了一处调用引入 errors 到每个文件）。
func errorsAs(err error, target **APIError) bool {
	for err != nil {
		if e, ok := err.(*APIError); ok {
			*target = e
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// parseOwnerFlag 解析命令行里的 --owner 覆盖（通常不需要，用环境变量即可）。
func parseOwnerFlag(args []string) (uint64, bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if strings.HasPrefix(arg, "--owner=") {
			if v, err := strconv.ParseUint(strings.TrimPrefix(arg, "--owner="), 10, 64); err == nil {
				return v, true
			}
		}
		if arg == "--owner" && i+1 < len(args) {
			if v, err := strconv.ParseUint(args[i+1], 10, 64); err == nil {
				return v, true
			}
		}
	}
	return 0, false
}
