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

## 1. 形态与启动

```
deepapps mcp        # stdio MCP server，由客户端拉起
```

| 环境变量 | 必填 | 默认 | 说明 |
| --- | --- | --- | --- |
| `DEEPAPPS_BASE_URL` | 否 | `http://127.0.0.1:9823` | 控制面地址（可指向远端） |
| `DEEPAPPS_API_KEY` | **是** | — | 调用方密钥，与命令面同一个 |
| `DEEPAPPS_OWNER` | **是** | — | 绑定的用户 ID；所有工具操作都落在这个用户下 |

也支持 `deepapps mcp --owner 42` 覆盖 owner（本地调试用）。

传输：**stdio**，newline-delimited JSON-RPC 2.0（MCP 标准）。
协议版本按客户端协商（SDK `modelcontextprotocol/go-sdk v1.8.0`，与 deeptalk 同版本）。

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

## 5. 客户端接入示例

```json
{
  "mcpServers": {
    "deepapps": {
      "command": "docker",
      "args": ["exec", "-i",
               "-e", "DEEPAPPS_API_KEY=<key>",
               "-e", "DEEPAPPS_OWNER=42",
               "-e", "DEEPAPPS_BASE_URL=http://127.0.0.1:9823",
               "deepapps", "/app/deepapps", "mcp"]
    }
  }
}
```

若 MCP 客户端与 deepapps 同机、且能访问 `127.0.0.1:9823`，也可以直接用二进制：

```json
{
  "mcpServers": {
    "deepapps": {
      "command": "/usr/local/bin/deepapps",
      "args": ["mcp"],
      "env": {
        "DEEPAPPS_BASE_URL": "http://127.0.0.1:9823",
        "DEEPAPPS_API_KEY": "<key>",
        "DEEPAPPS_OWNER": "42"
      }
    }
  }
}
```

---

## 6. 已知限制

- 只实现 **stdio** 传输；HTTP/SSE 传输未实现（多客户端共享时需要）。
- 一次工具调用只服务一个 owner；多用户场景要为每个用户起一个 MCP 进程。
- `app_put_files` 只接受 UTF-8 文本内容；二进制产物（图片、字体）暂不支持，需走命令面的 tar 上传。
- 环境变量里的密钥会出现在客户端配置文件中，注意该文件的权限。
