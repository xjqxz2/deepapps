# deepapps

AI 应用的容器管理器 —— deeptalk 的运行时后端。

deeptalk 在对话里让 AI 写代码，把产物交给 deepapps；deepapps 负责**构建镜像、跑容器、健康检查、
TTL 与闲置回收、崩溃观测、资源限制、镜像与卷清理、每用户网络管理**，并把结果通过 unix socket 回调给 deeptalk。

它不面向终端用户，唯一调用方是 deeptalk；唯一界面是 `:9823` 上的一组 JSON 接口。

```text
deeptalk ──HTTP :9823（X-Deepapps-Key）──▶ deepapps ──docker.sock──▶ 应用容器
    ▲                                          │                        │
    └──── unix socket /run/dt/internal.sock ───┘        dt-u<uid> 网络（不发布宿主端口）
```

## 快速开始

```bash
# 依赖：Go 1.26（本仓库约定用 gvm 安装的版本）
export PATH=$HOME/.gvm/gos/go1.26.0/bin:$PATH
export GOPROXY=https://goproxy.cn,direct
export GOCACHE=$PWD/.gocache GOMODCACHE=$PWD/.gomodcache GOPATH=$PWD/.gopath

make test     # 单测（不需要 Docker：用内存假引擎）
make smoke     # 端到端 HTTP 冒烟（鉴权/建应用/传源码/删应用）
make build     # 产出 bin/deepapps

DEEPAPPS_API_KEY=dev-key-1234567890abcdef \
DEEPAPPS_DATA_DIR=/tmp/deepapps-data \
./bin/deepapps
```

跑起来后：

```bash
curl -s localhost:9823/healthz                      # {"status":"ok","docker":"ok",...}
curl -s -X POST localhost:9823/v1/apps \
  -H 'X-Deepapps-Key: dev-key-1234567890abcdef' -H 'X-Deepapps-Owner: 42' \
  -H 'Content-Type: application/json' \
  -d '{"name":"demo","kind":"static"}'
```

## 接口一览

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/v1/apps` | 创建应用（只写库） |
| PUT | `/v1/apps/:id/source` | 上传源码 tar（≤40MB），每次分配新 revision |
| POST | `/v1/apps/:id/build` | **异步部署**：构建 → 起容器 → 健康检查 → 裁剪，立即返回 build_id |
| GET | `/v1/apps/:id/builds/:bid` | 构建状态与日志尾部 |
| POST | `/v1/apps/:id/start` \| `stop` \| `restart` | 启停 |
| POST | `/v1/apps/:id/rollback` | 用历史镜像秒级切回（`{revision}`） |
| DELETE | `/v1/apps/:id` | 删容器 + 卷 + 镜像 + 源码 + 库记录 |
| GET | `/v1/apps?owner=42` | 列表（含真实容器状态） |
| GET | `/v1/apps/:id` | 详情（容器状态、端口、stats、版本历史） |
| GET | `/v1/apps/:id/logs?tail=200` | 容器 stdout+stderr 尾部 |
| POST | `/v1/reconcile` | 强制与 Docker 实况对齐 |

失败统一返回 `{code, msg}`，`code` 是稳定字符串（`quota_exceeded`、`base_image_denied`、
`build_failed`、`container_gone`、`image_gone`、`source_too_large`…）。完整契约见
[SPEC_v1.0.0.md](SPEC_v1.0.0.md)。

## MCP Server（给 agent 用）

同一个二进制带一个 stdio MCP server，把控制面能力暴露成 13 个工具，agent / 编辑器可直接
完成「建应用 → 传源码 → 部署 → 排障」：

```bash
DEEPAPPS_BASE_URL=http://127.0.0.1:9823 \
DEEPAPPS_API_KEY=<key> DEEPAPPS_OWNER=42 \
./bin/deepapps mcp
```

工具：`app_list` / `app_get` / `app_create` / `app_put_files` / `app_deploy` /
`app_build_status` / `app_start` / `app_stop` / `app_restart` / `app_rollback` /
`app_logs` / `app_delete` / `app_reconcile`。

客户端配置示例（跑在部署机上时）：

```json
{
  "mcpServers": {
    "deepapps": {
      "command": "docker",
      "args": ["exec", "-i",
               "-e", "DEEPAPPS_API_KEY=<key>", "-e", "DEEPAPPS_OWNER=42",
               "-e", "DEEPAPPS_BASE_URL=http://127.0.0.1:9823",
               "deepapps", "/app/deepapps", "mcp"]
    }
  }
}
```

边界：owner 由环境变量固定（工具参数里没有 owner）、MCP 不暴露 `base_image`、
删除必须 `confirm=true`。完整契约见 [SPEC_v1.1.0.md](SPEC_v1.1.0.md)。

## 设计要点

- **每用户一个网络** `dt-u<uid>`，应用容器只加入自己的网络，不发布宿主端口。
- **Dockerfile 由 deepapps 生成**：只允许 alpine 族基础镜像（`alpine` / `node:22-alpine` /
  `python:3.12-alpine` / `golang:1.26-alpine`），`FROM ubuntu` 一律拒绝。静态应用用
  alpine + busybox httpd（约 8MB、1–3 秒构建），**不引入 nginx**。
- **容器硬化**：memory/swap 同值、cpus、pids-limit 128、cap-drop ALL、no-new-privileges、
  非 root、`/tmp` tmpfs、无宿主机挂载、无特权。
- **保留策略**：`{运行中} ∪ {最近 3 个 revision}`，部署结束即裁剪，永不删运行中的版本。
- **事件回调**：outbox 落库 + unix socket 投递，退避 `1s/5s/30s/2m/5m`；
  **回调失败不影响部署结果**。
- **重启后靠 label 对齐**：`deeptalk.managed/app/owner/revision/...`，不依赖内存状态。

更多细节（状态机、保留算法、已知坑）见 [AGENTS.md](AGENTS.md)。

## 部署

参见 [INSTALL.md](INSTALL.md)。简版：

```bash
# 目标机
mkdir -p /srv/deepapps/{data,backups} /srv/dt-run
cp docker-compose.prod.yml scripts/deploy.sh /srv/deepapps/
chown -R 10001:10001 /srv/deepapps/data
cd /srv/deepapps && cp .env.example .env && $EDITOR .env   # 填 API key
./deploy.sh latest
```

CI：push tag `v*` 且仓库变量 `DEPLOY_ENABLED=true` 时自动构建镜像并通过 SSH 直送目标机。
