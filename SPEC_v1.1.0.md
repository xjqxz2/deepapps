# deepapps MCP 面契约 · SPEC v1.1.0

> 本文件是 **v1.0.0 的增补**，只描述新增的 MCP 面。命令面与事件面仍以
> [SPEC_v1.0.0.md](SPEC_v1.0.0.md) 为准，未作修改。
> 版本：v1.1.0 ｜ 状态：已实现并上线

---

## 0. 为什么要有 MCP 面

deeptalk 是「AI 写代码」的地方，但写完代码之后怎么把它跑起来，目前需要一个
知道 deepapps 接口细节的调用方。MCP 面把**同一套能力**暴露成工具，让 agent / 编辑器
直接完成「建应用 → 传源码 → 部署 → 排障」这条链路。

关键约束（决定了实现形态）：

1. **不留第二条绕过路径**。MCP server 不直接调 `internal`，而是通过 HTTP 调控制面。
   白名单、限额、owner 隔离、状态机仍然只在服务端实现一次。
2. **owner 由进程环境固定**，不来自工具参数——模型无法通过参数跨用户操作。
3. **stdout 是协议通道**。stdio 传输下任何调试输出只能写 stderr。

---

## 1. 形态与传输

MCP 只有 **deeptalk 一个调用方**，且两者都是常驻服务，所以主传输是 **streamable HTTP**：

| 传输 | 地址 | 用途 |
| --- | --- | --- |
| **HTTP（主）** | `http://<deepapps>:9824/mcp` | deeptalk 作为 MCP 客户端直连；随主服务一起启动 |
| stdio（调试用） | `deepapps mcp` | 本机手工排障、跑探针脚本 |

HTTP 端点与命令面 **分开监听**（9823 / 9824）：命令面是普通 REST，MCP 是工具接口，
两者独立开关与限流，MCP 的长连接也不会拖慢命令面。

**鉴权与身份**（每个 HTTP 请求都要带）：

| 请求头 | 必填 | 说明 |
| --- | --- | --- |
| `X-Deepapps-Key` | 是 | 与命令面同一个调用方密钥，常量时间比较 |
| `X-Deepapps-Owner` | 是 | 归属用户；**会话级绑定**，不是工具参数 |

同一个 owner 复用同一个 MCP Server 实例（会话状态挂在 Server 上）；
不同 owner 相互隔离，模型无法通过工具参数越权。

探活：`GET /mcp/healthz` → `{"status":"ok"}`（不参与 MCP 协议）。

stdio 模式的环境变量：

| 环境变量 | 必填 | 默认 | 说明 |
| --- | --- | --- | --- |
| `DEEPAPPS_BASE_URL` | 否 | `http://127.0.0.1:9823` | 控制面地址（可指向远端） |
| `DEEPAPPS_API_KEY` | **是** | — | 调用方密钥，与命令面同一个 |
| `DEEPAPPS_OWNER` | **是** | — | 绑定的用户 ID；所有工具操作都落在这个用户下（仅 stdio 模式需要，HTTP 模式从请求头取） |

也支持 `deepapps mcp --owner 42` 覆盖 owner（本地调试用）。

协议：MCP（SDK `modelcontextprotocol/go-sdk v1.8.0`，与 deeptalk 同版本），
HTTP 传输遵循 MCP 的 streamable HTTP（POST + 可选 SSE）。

---

## 2. 工具清单（13 个）

命名统一 `app_` 前缀：agent 环境里工具很多，靠前缀判断作用域比读长描述省 token。

| 工具 | 参数 | 返回 | 说明 |
| --- | --- | --- | --- |
| `app_list` | `status?`, `limit?` | 应用列表 | 含真实容器状态、端口、到期时间 |
| `app_get` | `app_id` | 详情 | 容器 IP/端口/运行时长、stats、版本历史 |
| `app_create` | `name`, `kind`, `slug?`, `memory_mb?`, `cpu?`, `ttl_seconds?` | 应用记录 | 只登记，不构建 |
| `app_put_files` | `app_id`, `files[]` | `{revision, source_bytes, file_count}` | MCP 侧把文件列表打成 tar |
| `app_deploy` | `app_id`, `revision?`, `wait?`, `timeout_sec?` | `{success, status, container, build}` | 默认等待结果 |
| `app_build_status` | `app_id`, `build_id` | 构建记录 | 含 `log_tail` |
| `app_start` / `app_stop` / `app_restart` | `app_id` | 生命周期结果 | 幂等 |
| `app_rollback` | `app_id`, `revision` | 生命周期结果 | 秒级切回历史镜像 |
| `app_logs` | `app_id`, `tail?` | `{log, bytes, truncated}` | 容器 stdout+stderr |
| `app_request` | `app_id`, `method?`, `path?`, `headers?`, `body?`, `timeout_ms?` | `{status, headers, body, base64, bytes, truncated, duration_ms}` | **应用通道**：在应用里执行一次 HTTP 调用 |
| `app_delete` | `app_id`, `confirm` | `{deleted, removed}` | **必须 `confirm=true`** |
| `app_reconcile` | — | 对账结果 | 强制与 Docker 实况对齐 |

### 2.1 `app_put_files` 的 `files[]`

```json
{
  "app_id": "app_01j...",
  "files": [
    { "path": "index.html", "content": "<!doctype html>…" },
    { "path": "assets/app.js", "content": "console.log(1)", "executable": false }
  ]
}
```

校验（MCP 侧先挡一次，服务端还会再挡）：

- 拒绝绝对路径、`..`、反斜杠穿越、盘符形式、非规范写法（`./x`、`a//b`）；
- 重复路径直接报错；
- 总量 ≤ 40MB、文件数 ≤ 5000（与 `build.source_max_bytes` / `unpack_max_files` 对齐）；
- `executable=true` → 权限 0755，否则 0644。

### 2.2 `app_deploy` 的等待语义

`wait` 默认 `true`：MCP 侧轮询 `build_id`（2s 间隔，默认 300s 超时，最大 600s），
构建结束后再取一次应用详情，返回：

```json
{
  "success": true,
  "status": "running",
  "revision": 3,
  "container": { "name": "app-01j...", "state": "running", "ip": "172.22.0.2", "port": 8080 },
  "build": { "status": "built", "log_tail": "…" },
  "hint": "部署成功，应用已在运行。把 container.ip + container.port 告诉用户（公网地址由 deeptalk 反代）。"
}
```

- 构建失败 → `success=false, status=failed`，`build.log_tail` 带失败尾部；
- 构建成功但容器没跑起来 → `success=false, status=<app.status>` + `last_error`；
- 超时 → `success=false, status=timeout`，保留 `build`，可再调 `app_deploy` 或 `app_build_status`。

**为什么不把「失败」当协议错误**：模型需要读到 `status` 与 `log_tail` 才能向用户解释原因；
协议错误会让客户端重试或断开，反而丢了这些信息。

---

### 2.3 `app_request`：应用通道

同一个应用有两种用法：**人看页面，AI 调接口**。`app_request` 就是把后者接进来——
应用暴露的接口变成 agent 可以调用的能力（传参 → 拿返回值 → 继续推理）。

```json
{ "app_id": "app_01j...", "method": "POST", "path": "/api/sum", "body": "{\"a\":1,\"b\":2}" }
```

约束（都不可绕过）：

| 项 | 限制 | 为什么 |
| --- | --- | --- |
| 目标 | 只解析 `app_id` → 本 owner 的容器地址 | 不接受任意 URL，防 SSRF |
| 路径 | 必须以 `/` 开头，不接受 `://` 或 `//` | 同上 |
| 方法 | GET/POST/PUT/PATCH/DELETE/HEAD | 白名单 |
| 请求体 | ≤ 256KB | agent 误写不至于打爆内存 |
| 响应体 | ≤ 1MB，超出标记 `truncated` | 同上 |
| 超时 | 默认 30s，上限 120s | 对话里不能等太久 |
| 重定向 | **不跟随**，原样返回 302 与 Location | 跟过去等于允许跳到任意外部地址 |
| 二进制 | 非 UTF-8 响应转 base64 并标 `base64=true` | 模型读不了乱码 |

应用未运行返回 `app_not_running`（503）；越权与不存在都按 `app_not_found`（404）处理。

## 3. 错误传递

工具执行失败时返回 `IsError=true` 的**文本结果**，而不是 JSON-RPC error：

```
失败：镜像已被裁剪
错误码：image_gone
提示：该版本镜像已被保留策略清理，只能上传新源码后重新部署。
```

针对高频错误码附处理建议：`image_gone`、`invalid_state`、`quota_exceeded`、`docker_unavailable`。
其余错误原样带出 `code`，模型据此判断能否重试。

---

## 4. 安全边界

| 边界 | 做法 |
| --- | --- |
| 跨用户操作 | owner 来自进程环境变量，工具参数里**没有** owner 字段 |
| 基础镜像 | MCP 不暴露 `base_image`：白名单只存在于服务端，模型无权选择 |
| 删除保护 | 必须 `confirm=true`，否则在 MCP 侧就拒绝且**不发请求** |
| 路径穿越 | `app_put_files` 在 MCP 侧先校验，服务端二次校验 |
| 协议流 | 日志一律写 stderr，stdout 只放 JSON-RPC |
| 密钥 | 只从环境变量读，不落日志、不进工具参数 |

> 说明：MCP 面**没有新增权限**。它调用的每个接口都要求 `X-Deepapps-Key` 与 `X-Deepapps-Owner`，
> 与任何其它调用方走同一套校验。

---

## 5. deeptalk 侧接入（Go）

deeptalk 用同一个 SDK 做客户端，把 key 与 owner 放在 transport 上——**不是**每个工具参数：

```go
// 每个用户一个 session：owner 决定这个会话能操作谁的应用。
type headerTransport struct {
    base  http.RoundTripper
    key   string
    owner string
}

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
    clone := r.Clone(r.Context())
    clone.Header.Set("X-Deepapps-Key", t.key)
    clone.Header.Set("X-Deepapps-Owner", t.owner)
    return t.base.RoundTrip(clone)
}

client := mcp.NewClient(&mcp.Implementation{Name: "deeptalk", Version: "1.0.0"}, nil)
session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
    Endpoint:   "http://host.docker.internal:9824/mcp",
    HTTPClient: &http.Client{Transport: headerTransport{base: http.DefaultTransport, key: cfg.Key, owner: uid}},
    DisableStandaloneSSE: true, // 只要请求-响应，不需要服务端推送
}, nil)

res, err := session.CallTool(ctx, &mcp.CallToolParams{
    Name:      "app_deploy",
    Arguments: map[string]any{"app_id": appID},
})
```

deeptalk 的 compose 需要能解析 `host.docker.internal`：

```yaml
extra_hosts:
  - "host.docker.internal:host-gateway"
```

> deepapps 用 `network_mode: host` 且只监听回环，所以容器里的 deeptalk 必须走
> `host.docker.internal`，不能写 `127.0.0.1`（那是它自己的容器）。

## 6. 已知限制

- 一个 MCP 会话绑定一个 owner；多用户场景由 deeptalk 为每个用户开一个会话（同一进程内即可）。
- 服务端不主动推送（没有 server→client 通知），客户端可关掉独立 SSE 流。
- `app_put_files` 只接受 UTF-8 文本内容；二进制产物（图片、字体）暂不支持，需走命令面的 tar 上传。
- 环境变量里的密钥会出现在客户端配置文件中，注意该文件的权限。
