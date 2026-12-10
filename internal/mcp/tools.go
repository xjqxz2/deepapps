package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---------------------------------------------------------------- 参数定义

// listArgs 是 app_list 的参数。
type listArgs struct {
	Status string `json:"status,omitempty" jsonschema:"可选：按状态过滤，逗号分隔，例如 running,stopped"`
	Limit  int    `json:"limit,omitempty" jsonschema:"可选：返回条数，默认 50，最大 200"`
}

// appIDArgs 是只带 app_id 的参数。
type appIDArgs struct {
	AppID string `json:"app_id" jsonschema:"应用 ID（app_ 开头），可先用 app_list 查"`
}

// createArgs 是 app_create 的参数。
//
// 刻意**不**暴露 base_image：基础镜像由服务端按 kind 决定，
// 让模型自选镜像等于把白名单交给模型，那是安全边界不是便利项。
type createArgs struct {
	Name       string  `json:"name" jsonschema:"应用展示名，1-48 字；同一用户下不能重名"`
	Kind       string  `json:"kind" jsonschema:"应用形态：static（纯静态）/ node / python / go"`
	Slug       string  `json:"slug,omitempty" jsonschema:"可选：公网路径片段（小写字母数字短横线，≤32）；不填则从 name 派生"`
	MemoryMB   int64   `json:"memory_mb,omitempty" jsonschema:"可选：内存上限 MB，默认 128，范围 32-2048"`
	CPU        float64 `json:"cpu,omitempty" jsonschema:"可选：CPU 核数，默认 0.5，范围 0.05-4.0"`
	TTLSeconds int     `json:"ttl_seconds,omitempty" jsonschema:"可选：TTL 秒数，默认 3600；传 -1 表示永不过期"`
}

// putFilesArgs 是 app_put_files 的参数。
type putFilesArgs struct {
	AppID string       `json:"app_id" jsonschema:"应用 ID"`
	Files []SourceFile `json:"files" jsonschema:"源码文件列表；static 必须含 index.html"`
}

// deployArgs 是 app_deploy 的参数。
type deployArgs struct {
	AppID      string `json:"app_id" jsonschema:"应用 ID"`
	Revision   uint32 `json:"revision,omitempty" jsonschema:"可选：指定要部署的版本号；不填则部署最新上传的版本"`
	Wait       *bool  `json:"wait,omitempty" jsonschema:"可选：是否等待构建与健康检查结束，默认 true。wait=false 时立刻返回 build_id"`
	TimeoutSec int    `json:"timeout_sec,omitempty" jsonschema:"可选：等待超时秒数，默认 300，最大 600"`
}

// buildStatusArgs 是 app_build_status 的参数。
type buildStatusArgs struct {
	AppID   string `json:"app_id" jsonschema:"应用 ID"`
	BuildID string `json:"build_id" jsonschema:"app_deploy 返回的 build_id"`
}

// rollbackArgs 是 app_rollback 的参数。
type rollbackArgs struct {
	AppID    string `json:"app_id" jsonschema:"应用 ID"`
	Revision uint32 `json:"revision" jsonschema:"目标版本号（必须是该应用构建成功过的历史版本）"`
}

// logsArgs 是 app_logs 的参数。
type logsArgs struct {
	AppID string `json:"app_id" jsonschema:"应用 ID"`
	Tail  int    `json:"tail,omitempty" jsonschema:"可选：日志行数，默认 200，最大 2000"`
}

// requestArgs 是 app_request 的参数。
type requestArgs struct {
	AppID     string            `json:"app_id" jsonschema:"应用 ID（必须正在运行）"`
	Method    string            `json:"method,omitempty" jsonschema:"可选：GET/POST/PUT/PATCH/DELETE/HEAD，默认 GET"`
	Path      string            `json:"path,omitempty" jsonschema:"可选：应用内路径，以 / 开头，默认 /"`
	Headers   map[string]string `json:"headers,omitempty" jsonschema:"可选：附加请求头"`
	Body      string            `json:"body,omitempty" jsonschema:"可选：请求体（JSON 或纯文本），上限 256KB"`
	TimeoutMS int               `json:"timeout_ms,omitempty" jsonschema:"可选：超时毫秒，默认 30000，上限 120000"`
}

// deleteArgs 是 app_delete 的参数。
type deleteArgs struct {
	AppID   string `json:"app_id" jsonschema:"应用 ID"`
	Confirm bool   `json:"confirm" jsonschema:"必须显式传 true：删除会一并清理容器、数据卷、镜像与源码，不可恢复"`
}

// ---------------------------------------------------------------- 工具注册

// registerTools 注册全部工具。
//
// 命名统一用 app_ 前缀：模型在工具很多的环境里靠前缀判断作用域，
// 比每个工具都写一遍 "deepapps 的..." 更省 token。
func (s *Server) registerTools(server *mcpsdk.Server) {
	// 1) 列表
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        "app_list",
		Description: "列出当前用户的应用（含真实容器状态、端口、到期时间）。不确定 app_id 时先调用它。",
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, args listArgs) (*mcpsdk.CallToolResult, any, error) {
		out, err := s.client.ListApps(ctx, args.Status, args.Limit)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(decodeRaw(out)), nil, nil
	})

	// 2) 详情
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name: "app_get",
		Description: "查看单个应用详情：应用状态、容器实况（IP/端口/运行时长）、CPU 与内存占用、" +
			"版本历史（含哪些版本还能回滚）。部署后用它拿 IP 与端口。",
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, args appIDArgs) (*mcpsdk.CallToolResult, any, error) {
		out, err := s.client.GetApp(ctx, args.AppID)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(decodeRaw(out)), nil, nil
	})

	// 3) 创建
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name: "app_create",
		Description: "创建一个应用记录（只登记，不构建）。kind 决定基础镜像与启动方式：" +
			"static→alpine+busybox httpd，node→node:22-alpine，python→python:3.12-alpine，go→golang 构建 + alpine 运行。",
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, args createArgs) (*mcpsdk.CallToolResult, any, error) {
		payload := map[string]any{
			"name": args.Name,
			"kind": args.Kind,
		}
		if args.Slug != "" {
			payload["slug"] = args.Slug
		}
		if args.MemoryMB > 0 {
			payload["memory_mb"] = args.MemoryMB
		}
		if args.CPU > 0 {
			payload["cpu"] = args.CPU
		}
		if args.TTLSeconds != 0 {
			payload["ttl_seconds"] = args.TTLSeconds
		}
		out, err := s.client.CreateApp(ctx, payload)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(decodeRaw(out)), nil, nil
	})

	// 4) 上传源码
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name: "app_put_files",
		Description: "上传源码文件（整目录一次性传），返回新的 revision 号。每次调用都会产生新版本，" +
			"所以改完源码重新上传、再 app_deploy 即可。static 必须含 index.html。",
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, args putFilesArgs) (*mcpsdk.CallToolResult, any, error) {
		archive, err := BuildSourceTar(args.Files)
		if err != nil {
			return errResult(err), nil, nil
		}
		out, err := s.client.UploadSource(ctx, args.AppID, bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(map[string]any{
			"upload": decodeRaw(out),
			"next":   "源码已就绪，下一步调用 app_deploy（不传 revision 即部署这个最新版本）",
		}), nil, nil
	})

	// 5) 部署
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name: "app_deploy",
		Description: "部署：构建镜像 → 起容器 → 健康检查 → 裁剪旧版本。默认等到有结果再返回，" +
			"返回值里的 success/status 才是准的；构建失败会带上日志尾部。",
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, args deployArgs) (*mcpsdk.CallToolResult, any, error) {
		out, err := s.client.Deploy(ctx, args.AppID, args.Revision)
		if err != nil {
			return errResult(err), nil, nil
		}

		wait := true
		if args.Wait != nil {
			wait = *args.Wait
		}
		if !wait {
			return jsonResult(map[string]any{
				"deploy": decodeRaw(out),
				"next":   "已入队。用 app_build_status 轮询 build_id，或用 app_get 看 app.status",
			}), nil, nil
		}

		timeout := time.Duration(args.TimeoutSec) * time.Second
		if timeout <= 0 {
			timeout = 300 * time.Second
		}
		if timeout > 600*time.Second {
			timeout = 600 * time.Second
		}
		return s.waitDeploy(ctx, args.AppID, out, timeout)
	})

	// 6) 构建状态
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        "app_build_status",
		Description: "查询一次构建的状态与日志尾部（用于部署失败排障）。",
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, args buildStatusArgs) (*mcpsdk.CallToolResult, any, error) {
		out, err := s.client.BuildStatus(ctx, args.AppID, args.BuildID)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(decodeRaw(out)), nil, nil
	})

	// 7-9) 生命周期
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        "app_start",
		Description: "启动应用（容器已存在就秒级恢复，否则按当前镜像重建）。已运行时幂等返回。",
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, args appIDArgs) (*mcpsdk.CallToolResult, any, error) {
		return s.lifecycle(ctx, args.AppID, actionStart)
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        "app_stop",
		Description: "停止应用（只停容器，不删数据；下次 start 秒级恢复）。",
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, args appIDArgs) (*mcpsdk.CallToolResult, any, error) {
		return s.lifecycle(ctx, args.AppID, actionStop)
	})

	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        "app_restart",
		Description: "重启应用（不重新构建）。改了环境变量或进程卡死时用。",
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, args appIDArgs) (*mcpsdk.CallToolResult, any, error) {
		return s.lifecycle(ctx, args.AppID, actionRestart)
	})

	// 10) 回滚
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name: "app_rollback",
		Description: "回滚到历史版本（秒级，不重新构建）。返回 image_gone 说明该版本镜像已被保留策略清理，" +
			"只能改源码后重新部署。",
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, args rollbackArgs) (*mcpsdk.CallToolResult, any, error) {
		if args.Revision == 0 {
			return errResult(fmt.Errorf("revision 必须为正数")), nil, nil
		}
		out, err := s.client.Rollback(ctx, args.AppID, args.Revision)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(decodeRaw(out)), nil, nil
	})

	// 11) 日志
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name:        "app_logs",
		Description: "读取容器 stdout/stderr 的尾部（最多 2000 行）。应用起不来、接口报错时先看它。",
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, args logsArgs) (*mcpsdk.CallToolResult, any, error) {
		out, err := s.client.Logs(ctx, args.AppID, args.Tail)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(decodeRaw(out)), nil, nil
	})

	// 12) 删除
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name: "app_delete",
		Description: "删除应用：容器 + 数据卷 + 全部镜像 + 源码目录，**不可恢复**。" +
			"必须在用户明确要求删除时调用，并且 confirm=true。",
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, args deleteArgs) (*mcpsdk.CallToolResult, any, error) {
		if !args.Confirm {
			return errResult(fmt.Errorf("删除不可恢复：请先向用户确认，然后再调用并传 confirm=true")), nil, nil
		}
		out, err := s.client.Delete(ctx, args.AppID)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(decodeRaw(out)), nil, nil
	})

	// 13) 调用应用（应用通道）
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name: "app_request",
		Description: "在你写的应用里执行一次 HTTP 调用，拿回状态码与响应体。" +
			"应用不只是给用户看的页面：它暴露的接口可以当成工具来用（传参、拿结果、再继续推理）。" +
			"只能调用本应用自己的地址，不接受任意 URL。",
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, args requestArgs) (*mcpsdk.CallToolResult, any, error) {
		payload := map[string]any{}
		if args.Method != "" {
			payload["method"] = args.Method
		}
		if args.Path != "" {
			payload["path"] = args.Path
		}
		if len(args.Headers) > 0 {
			payload["headers"] = args.Headers
		}
		if args.Body != "" {
			payload["body"] = args.Body
		}
		if args.TimeoutMS > 0 {
			payload["timeout_ms"] = args.TimeoutMS
		}
		out, err := s.client.Invoke(ctx, args.AppID, payload)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(decodeRaw(out)), nil, nil
	})

	// 14) 对账
	mcpsdk.AddTool(server, &mcpsdk.Tool{
		Name: "app_reconcile",
		Description: "强制让数据库与 Docker 实况对齐（收养手工起的容器、修正漂移状态、清理空网络）。" +
			"怀疑「库里说有、实际没有」时用它。",
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, _ struct{}) (*mcpsdk.CallToolResult, any, error) {
		out, err := s.client.Reconcile(ctx)
		if err != nil {
			return errResult(err), nil, nil
		}
		return jsonResult(decodeRaw(out)), nil, nil
	})
}

// ---------------------------------------------------------------- 内部实现

// lifecycle 统一处理 start/stop/restart。
func (s *Server) lifecycle(ctx context.Context, appID, action string) (*mcpsdk.CallToolResult, any, error) {
	out, err := s.client.Lifecycle(ctx, appID, action)
	if err != nil {
		return errResult(err), nil, nil
	}
	return jsonResult(decodeRaw(out)), nil, nil
}

// waitDeploy 轮询构建状态直到出结果，然后汇总应用最终状态。
//
// 为什么在 MCP 侧做等待：MCP 工具调用是同步的，模型没法自己「睡 10 秒再查」；
// 让它连续调用 5 次 app_build_status 既费 token 又容易判断错。
//
// 返回结构固定包含 success / status / container，模型据此决定下一步。
func (s *Server) waitDeploy(ctx context.Context, appID string, deployRaw json.RawMessage, timeout time.Duration) (*mcpsdk.CallToolResult, any, error) {
	var deploy struct {
		BuildID  string `json:"build_id"`
		Revision uint32 `json:"revision"`
	}
	if err := json.Unmarshal(deployRaw, &deploy); err != nil || deploy.BuildID == "" {
		return jsonResult(map[string]any{
			"deploy":  decodeRaw(deployRaw),
			"success": false,
			"hint":    "没拿到 build_id，用 app_get 查看应用状态",
		}), nil, nil
	}

	deadline := time.Now().Add(timeout)
	var lastBuild json.RawMessage
	for {
		if ctx.Err() != nil {
			return errResult(ctx.Err()), nil, nil
		}

		raw, err := s.client.BuildStatus(ctx, appID, deploy.BuildID)
		if err != nil {
			// 查询失败不立刻放弃：控制面可能正在重启，退避后重试到超时。
			s.logger.Warn("查询构建状态失败，稍后重试", "build_id", deploy.BuildID, "err", err)
		} else {
			lastBuild = raw
			var b struct {
				Status     string `json:"status"`
				Error      string `json:"error"`
				LogTail    string `json:"log_tail"`
				Image      string `json:"image"`
				Revision   uint32 `json:"revision"`
				DurationMS int64  `json:"duration_ms"`
			}
			if err := json.Unmarshal(raw, &b); err == nil {
				switch b.Status {
				case "built", "running":
					// 构建完成 ≠ 部署完成：镜像建好后还有起容器 + 健康检查，
					// Python/Node 首次拉基础镜像时这段时间能到十几秒。
					// 只等 build 状态会提前返回 status=building，让模型误判失败。
					return s.awaitAppSettled(ctx, appID, raw, deadline)
				case "failed":
					return jsonResult(map[string]any{
						"success": false,
						"status":  "failed",
						"build":   decodeRaw(raw),
						"hint": "构建失败。把 error 与 log_tail 的尾部原样告诉用户，" +
							"不要自己编原因；常见原因是缺依赖或缺必需文件。",
					}), nil, nil
				}
			}
		}

		if time.Now().After(deadline) {
			return jsonResult(map[string]any{
				"success": false,
				"status":  "timeout",
				"build":   decodeRaw(lastBuild),
				"hint":    "等待超时。可以再调 app_deploy（会返回同一个 build_id）或用 app_build_status 继续查。",
			}), nil, nil
		}

		select {
		case <-ctx.Done():
			return errResult(ctx.Err()), nil, nil
		case <-time.After(2 * time.Second):
		}
	}
}

// awaitAppSettled 等到应用进入终态（running / failed / stopped / recycled）。
//
// 轮询的是应用详情而不是构建记录：构建 built 之后，DeployBuilt 还要
// 建容器、start、等健康检查，这段时间应用状态是 building/starting。
func (s *Server) awaitAppSettled(ctx context.Context, appID string, buildRaw json.RawMessage, deadline time.Time) (*mcpsdk.CallToolResult, any, error) {
	var last json.RawMessage
	for {
		if ctx.Err() != nil {
			return errResult(ctx.Err()), nil, nil
		}

		detail, err := s.client.GetApp(ctx, appID)
		if err == nil {
			last = detail
			var d struct {
				App struct {
					Status    string `json:"status"`
					LastError string `json:"last_error"`
				} `json:"app"`
				Container *struct {
					State string `json:"state"`
				} `json:"container"`
			}
			if json.Unmarshal(detail, &d) == nil {
				switch d.App.Status {
				case "running":
					if d.Container != nil && d.Container.State == "running" {
						return s.deploySucceeded(ctx, appID, detail, buildRaw)
					}
					// 状态 running 但容器还没就绪：继续等一小会儿。
				case "failed", "stopped", "recycled":
					return jsonResult(map[string]any{
						"success":    false,
						"status":     d.App.Status,
						"last_error": d.App.LastError,
						"build":      decodeRaw(buildRaw),
						"hint": "镜像构建成功，但应用没跑起来。把 last_error 原样转述给用户，" +
							"再用 app_logs 看容器输出；不要自己编原因。",
					}), nil, nil
				}
			}
		} else {
			s.logger.Warn("查询应用状态失败，稍后重试", "app_id", appID, "err", err)
		}

		if time.Now().After(deadline) {
			return jsonResult(map[string]any{
				"success": false,
				"status":  "timeout",
				"app":     decodeRaw(last),
				"build":   decodeRaw(buildRaw),
				"hint":    "等待超时（应用仍在启动或健康检查未通过）。用 app_get / app_logs 继续排查。",
			}), nil, nil
		}

		select {
		case <-ctx.Done():
			return errResult(ctx.Err()), nil, nil
		case <-time.After(time.Second):
		}
	}
}

// deploySucceeded 组装「部署成功」的汇总结果。
//
// preloaded 是调用方已经取到的应用详情（避免重复请求）；为空时自己取一次。
func (s *Server) deploySucceeded(ctx context.Context, appID string, preloaded, buildRaw json.RawMessage) (*mcpsdk.CallToolResult, any, error) {
	detailRaw := preloaded
	if len(detailRaw) == 0 {
		fetched, err := s.client.GetApp(ctx, appID)
		if err != nil {
			// 构建成功但详情查不到：仍然算「构建成功」，把不确定性说清楚。
			return jsonResult(map[string]any{
				"success": true,
				"status":  "built",
				"build":   decodeRaw(buildRaw),
				"hint":    "镜像构建成功，但读取应用详情失败，请用 app_get 再确认一次",
			}), nil, nil
		}
		detailRaw = fetched
	}

	var detail struct {
		App struct {
			Status    string `json:"status"`
			Revision  uint32 `json:"revision"`
			LastError string `json:"last_error"`
			Slug      string `json:"slug"`
		} `json:"app"`
		Container *struct {
			Name  string `json:"name"`
			State string `json:"state"`
			IP    string `json:"ip"`
			Port  int    `json:"port"`
		} `json:"container"`
		Stats json.RawMessage `json:"stats"`
	}
	_ = json.Unmarshal(detailRaw, &detail)

	running := detail.App.Status == "running" && detail.Container != nil && detail.Container.State == "running"

	result := map[string]any{
		"success":   running,
		"status":    detail.App.Status,
		"revision":  detail.App.Revision,
		"slug":      detail.App.Slug,
		"build":     decodeRaw(buildRaw),
		"container": detail.Container,
		"stats":     decodeRaw(detail.Stats),
	}
	if running {
		result["hint"] = "部署成功，应用已在运行。把 container.ip + container.port 或公开路径告诉用户。" +
			"应用暴露的接口可以继续用 app_request 调用。"
	} else {
		result["hint"] = "镜像构建成功但容器未处于运行态，用 app_logs 看容器输出，把 last_error 原样转述给用户。"
		result["last_error"] = detail.App.LastError
	}
	return jsonResult(result), nil, nil
}

// decodeRaw 把 json.RawMessage 转成可序列化的值，避免输出里出现 base64。
//
// encoding/json 对 json.RawMessage 会原样输出，但套在 map[string]any 里
// 再编码时会走 []byte 分支变成 base64——这是很容易踩的坑，必须显式解码。
func decodeRaw(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return strings.TrimSpace(string(raw))
	}
	return out
}
