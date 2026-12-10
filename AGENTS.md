# AGENTS.md — deepapps

> **给 AI 代理和人类贡献者：动手前先读完本文件。**
> 本文件是项目的唯一事实来源（single source of truth）。任何改变**架构、流程、命令、约定、已知坑**的提交，
> 必须在同一提交内更新本文件。不要新建第二份说明文档来替代它。

---

## 1. 项目是什么

deepapps 是 **AI 应用的容器管理器**。deeptalk 在对话里让 AI 写代码，把产物交给 deepapps，
deepapps 负责构建镜像、跑容器、做健康检查、按 TTL/闲置回收、向 deeptalk 回调事件。

它**不是**给终端用户用的服务：唯一调用方是 deeptalk（HTTP + 共享密钥），
唯一对外界面是 `:9823` 上的一组 JSON 接口。

| 职责 | 不负责 |
| --- | --- |
| 镜像构建、容器启停、健康检查 | 用户体系、登录鉴权（除调用方密钥） |
| TTL 与闲置回收、崩溃观测、资源限制 | 套餐计费、审计日志、对话 |
| 镜像与卷清理、每用户网络管理 | 任何前端页面 |
| 向 deeptalk 回调事件 | 反向代理公网入口 |

**边界硬约束**：deepapps 不 import deeptalk 的任何包，也不读它的数据库。

---

## 2. 技术栈

- Go 1.26 / Gin v1.12 / GORM v1.31 / SQLite（纯 Go 驱动 `glebarez/sqlite`，`CGO_ENABLED=0`）
- Docker Engine API：官方 SDK `github.com/docker/docker v28.5.2+incompatible`
- MCP：官方 SDK `github.com/modelcontextprotocol/go-sdk v1.8.0`（与 deeptalk 同版本），主传输 streamable HTTP
- 日志 `log/slog`；配置 `yaml.v3` + `DEEPAPPS_*` 环境变量
- ID：小写 ULID（`app_` / `bld_` / `evt_` 前缀）
- 无前端

---

## 3. 目录结构

```text
cmd/deepapps       入口：只 New/Add/Run/Waiting
bootstrap          组合根：配置、日志、DB、Docker、后台任务、HTTP、优雅关闭
apis               控制器（只绑定/校验/编排/写响应）
  middleware       auth（密钥+owner）、requestid、recovery、accesslog
  requests         入参 DTO + Bind()
  responses        出参 DTO + 错误信封 + 错误码
  v1               按 v1 分的控制器
internal
  config           配置结构（多包共享，禁止反向依赖 bootstrap）
  docker           Engine API 封装：**唯一**接触 SDK 类型的包（含 Fake 假引擎）
  app              应用业务：生命周期、部署流水线、源码、裁剪、限额
  build            revision 状态、worker 池、Dockerfile 模板
  event            事件 outbox + unix socket 投递（重试/续投）
  recycle          TTL 与闲置回收（判定是纯函数）
  reconcile        与 Docker 实况对齐、收养容器
  gateway          路径网关：/apps/<app_id> → 应用容器（nginx 的前置路由）
                  另有 app_request：agent 直接调用应用接口（应用通道）
  mcp              MCP server：把控制面能力暴露成 13 个工具（HTTP 端点 + stdio 调试）
  model            ULID 与可注入时钟
  testutil         单测专用：临时库与测试配置
pkg/tarload        安全解包（路径校验、体积限制）
pkg/unixhttp       unix socket HTTP 客户端
migrations         建表 SQL（go:embed 进二进制）
configs            app.yaml / app-prod.yaml
scripts            deploy.sh（服务器端）、smoke.sh（本地冒烟）
```

**依赖方向**：`cmd → bootstrap → apis → internal/* → pkg/*`。
`apis` 不 import `bootstrap`；`internal` 不 import `apis`/`bootstrap`；`pkg` 不 import 业务包。
`build` **不** import `app`：构建成功后要起容器，用消费方接口 `build.OnBuilt` 注入，`bootstrap` 里 `builds.SetOnBuilt(apps)`。

---

## 4. 本地开发

```bash
# 依赖与缓存都放仓库内（.gocache/.gomodcache/.gopath），避免写 $HOME 被沙箱拦
export PATH=$HOME/.gvm/gos/go1.26.0/bin:$PATH
export GOPROXY=https://goproxy.cn,direct
export GOCACHE=$PWD/.gocache GOMODCACHE=$PWD/.gomodcache GOPATH=$PWD/.gopath GOSUMDB=sum.golang.google.cn

make build     # 产出 bin/deepapps
make test      # go test ./...
make vet       # go vet ./...
make fmt       # gofmt -w
make smoke     # 不需要 Docker：起进程跑完整 HTTP 流程
```

运行（本地无 Docker 也能起，只是 healthz 会返回 degraded）：

```bash
DEEPAPPS_API_KEY=dev-key-1234567890abcdef \
DEEPAPPS_DATA_DIR=/tmp/deepapps-data \
./bin/deepapps
```

MCP 端点随主服务启动（默认 `127.0.0.1:9824/mcp`，给 deeptalk 用）。
本机排障可以用 stdio 模式：

```bash
DEEPAPPS_BASE_URL=http://127.0.0.1:9823 \
DEEPAPPS_API_KEY=<key> DEEPAPPS_OWNER=42 \
./bin/deepapps mcp
```

**开发机没有 Docker daemon 是常态**：`internal/docker/fake.go` 是内存实现，
单测全部基于它；真实 daemon 只在部署机上验证。

---

## 5. 构建、测试与检查

```bash
make test && make vet && gofmt -l ./cmd ./apis ./bootstrap ./internal ./pkg   # 必须全绿
make smoke                                                                    # 端到端 HTTP 冒烟
```

单测覆盖（都已在 CI 里跑）：

| 文件 | 覆盖点 |
| --- | --- |
| `internal/recycle/policy_test.go` | TTL / 闲置判定边界（含「恰好到期」） |
| `internal/app/prune_test.go` | 保留集合（含「运行中是最老版本」） |
| `internal/event/dispatcher_test.go` | 退避重试、放弃、同 app 顺序、seq 续号 |
| `internal/build/dockerfile_test.go` | 白名单、四种模板、必需文件、镜像命名 |
| `internal/app/limits_test.go` | 网络名、slug、限额区间、白名单错误码 |
| `pkg/tarload/unpack_test.go` | 路径穿越、链接丢弃、体积/条目限制 |
| `internal/docker/errors_test.go` | daemon 不可用归一为 `docker_unavailable` |
| `internal/app/lifecycle_test.go` | 创建/部署/停止/启动/回滚/回收/删除/越权/状态守卫 |
| `internal/mcp/source_test.go` | 文件列表 → tar：路径穿越、重复、体积上限、可执行位 |
| `internal/mcp/client_test.go` | 鉴权头、{code,msg} 映射、上传 Content-Length、探活容忍 503 |
| `internal/mcp/tools_test.go` | 内存传输跑真实协议：13 个工具、删除需 confirm、错误码透传、参数透传 |
| `internal/mcp/http_test.go` | HTTP 传输（deeptalk 的真实连法）：鉴权、owner 绑定与隔离、探活 |

---

## 6. 部署

拓扑：deepapps 跑在目标机上，**唯一**持有 `/var/run/docker.sock`，以非 root + docker 组运行。

```text
GitHub Actions → 构建并推 ghcr.io/xjqxz2/deepapps:<tag>
               → ssh 目标机执行 /srv/deepapps/deploy.sh <tag>
               → 目标机自己 pull（.env 里 DEEPAPPS_IMAGE 指向 ghcr.1ms.run 镜像源）
```

**不搬运镜像**（与 deepbbs 一致）：CI 只发一条 SSH 命令，镜像由目标机从 registry 拉。
国内直连 ghcr.io 慢，所以 `.env` 里把 `DEEPAPPS_IMAGE` 配成镜像源；
`SKIP_PULL=1 ./deploy.sh <tag>` 可用服务器本地镜像（手工构建时）。

服务器目录：`/srv/deepapps`（compose + .env + deploy.sh + data/）、`/srv/dt-run`（事件 socket 共享目录）。

**配置在哪**（与 deeptalk 一致）：应用配置全部在 `configs/app.yaml` + `configs/app-prod.yaml`，
随镜像发布。`.env` 只放三样：镜像坐标、密钥（`DEEPAPPS_API_KEY`）、宿主侧路径
（`HOST_DATA_DIR` / `HOST_RUN_DIR` / `DOCKER_GID`）。
不要把配置项写进 `.env`——环境变量优先级最高，会悄悄盖掉 yaml（宿主路径还会被
`env_file` 注入容器，把 `/app/data` 覆盖成宿主路径）。

必须的 GitHub 配置：

| 类型 | 名称 | 值 |
| --- | --- | --- |
| secret | `DEPLOY_HOST` | 目标机地址 |
| secret | `DEPLOY_USER` | 部署用户（需在 docker 组） |
| secret | `DEPLOY_SSH_KEY` | 私钥 |
| secret | `DEPLOY_KNOWN_HOSTS` | `ssh-keyscan` 结果 |
| var | `DEPLOY_ENABLED` | `true` 才允许 tag 自动部署 |
| var | `DEPLOY_PATH` | `/srv/deepapps` |

开关判断放在 **job 内部**而不是 job 级 `if`：job 级 `if` 在 environment 生效前求值，
读不到 Environment 层级配置的变量。

**关键取舍：容器用 `network_mode: host`。** 应用容器跑在宿主 daemon 上、位于 `dt-u<uid>` 网络，
Docker 默认隔离不同 bridge，容器内的 deepapps 连不上应用容器 IP，健康检查与 `/apps/` 转发都做不了。
用 host 网络解决「能连应用容器」。

**与 deeptalk 的互调靠双绑地址，不靠任何转发进程**：
`app.addr` / `mcp.listen` 支持逗号分隔多个地址，生产绑两个——

| 地址 | 给谁用 |
| --- | --- |
| `127.0.0.1:9823/9824` | 本机进程、健康检查、deploy.sh |
| `172.17.0.1:9823/9824` | deeptalk 容器（`host.docker.internal` 指向 docker0 网关） |

两个都是私有地址，公网到不了。**不要用 socat / nginx stream 做端口转发**——
那是把一个内部依赖变成两个；也不要绑 `0.0.0.0`（会暴露到公网，已发生过事故）。

---

## 7. 架构要点（改代码前必读）

### 7.1 数据模型与状态机

三张表：`apps`、`builds`（= 一个 revision）、`events`（outbox）。
**一个 revision = 一份源码目录 `src/<app>/r<N>/` + 一个镜像 `deepapps/<app>:r<N>`**，编号天然对齐。

- `apps.status`：`stopped / building / starting / running / failed / recycled`
- `builds.status`：`submitted / building / built / running / failed / superseded`
- 约束：同一 app 至多一个 `running` 的 revision（`MarkRunning` 在事务里保证）。

详细迁移表见 `SPEC_v1.0.0.md` 第 2 节。

### 7.2 部署流水线（`POST /build` 是「部署」而不是「只构建」）

```text
入队 → 抢占(submitted/failed→building) → 发 build.started → 生成 Dockerfile
     → ImageBuild（daemon 内建 builder）→ 成功发 build.succeeded
     → app.DeployBuilt：确保网络/卷 → 停删旧容器 → 建新容器 → start → 健康检查
     → 成功：app.status=running + 发 app.started + 裁剪
     → 失败：清理容器 + app.status=failed + 发 app.crashed + 裁剪
```

并发：全局 2、单用户 1，队列 64。**不用固定 worker+channel**（会队头阻塞：同用户第二个任务占住
worker 等配额，挡住别的用户），而是调度器每轮只挑满足并发条件的任务。

### 7.3 镜像与 Dockerfile

**Dockerfile 由 deepapps 生成**，调用方无权提供 `FROM`——这是白名单唯一的落地方式。

| kind | 运行镜像 | 入口 |
| --- | --- | --- |
| `static` | `alpine:3.20` + `busybox-extras` | `httpd -f -p 8080 -h /app`（busybox 的 httpd，Alpine 拆到 extras 包） |
| `node` | `node:22-alpine` | `npm start` |
| `python` | `python:3.12-alpine` | `python app.py` |
| `go` | `golang:1.26-alpine` 构建 + `alpine:3.20` 运行 | 静态二进制 |

**静态应用不用 nginx**：busybox 镜像约 8MB、构建 1–3 秒，只有一条运行路径；
SPA 用 hash 路由，不需要任何 rewrite 规则。

### 7.4 容器硬化（硬编码，不可配置）

`--memory` + `--memory-swap` 同值（禁 swap）、`--cpus`、`--pids-limit 128`、
`--cap-drop ALL`、`no-new-privileges`、非 root（65532 / node 的 1000）、
`/tmp` tmpfs（noexec）、**不发布宿主端口**、只加入 `dt-u<uid>` 网络、
不挂宿主目录、不加 `--device`、不 privileged。

`CreateContainer` 里对网络名与资源限制有断言：参数不对直接拒绝创建，而不是"尽量改正"。

### 7.5 保留策略

保留集合 = `{运行中 revision} ∪ {最近 3 个}`。部署结束（**成功或失败**）都裁剪一次。
**永不删运行中的 revision**：只按版本号裁剪，会把回滚回来的老版本删掉。

裁剪时镜像名优先取库里的 `builds.image`，为空则按 `deepapps/<app>:r<N>` 推导——
只依赖库列会漏删（历史/收养数据该列为空）。

### 7.6 生命周期（TTL 滑动 + 按需冷启动）

- **TTL 是滑动的**：`expires_at = last_access_at + ttl_seconds`，默认 1 天。
  即「从最后一次使用开始算存活时间」：t0 启动、t0+0.5d 最后使用 → t0+1.5d 到期。
  `ttl_seconds=0` 表示永不过期。
- `last_access_at` 的更新来源（都会顺延到期时间）：
  start / restart / rollback 成功；**页面被访问**（`/apps/` 网关，60 秒节流）；
  **接口被调用**（`app_request`）；巡检发现容器网卡累计字节增长。
- 闲置回收默认**关闭**（`recycle.idle = 0`）：它和滑动 TTL 冲突——
  30 分钟没访问就回收，1 天的 TTL 就失去意义。需要时仍可开启。
- **到期不是删除，是关机**：回收 = 停容器 + 删容器，镜像与源码保留（受保留策略约束）。
- **下次访问自动冷启动**：`/apps/<id>/` 或 `app_request` 命中 `stopped` / `recycled`
  的应用时，网关会拉起容器（重建容器 → 等健康检查 → 重置 TTL）再转发，
  最多等 `gateway.cold_start_timeout_sec`（默认 25 秒），超时返回 503 `app_starting`
  并带 `Retry-After`。用户感知是「第一次打开慢一点」，而不是挂掉。
- `failed` 的应用**不会**被盲目拉起：那需要重新部署，继续返回 503。
- **运行期不做周期健康探测**：那会产生我们自己的流量，把闲置判定永远刷新。

### 7.7 事件回调

- 传输：unix socket `/run/dt/internal.sock`（**不走 TCP**：应用容器与 deepapps 同宿主，
  走 TCP 就能伪造事件）。
- 先落库再投递（outbox）；`seq` 每 app 单调，事务内 `MAX+1`，唯一索引兜底。
- 同一 app 严格按 seq 串行；不同 app 并行 4 路。
- 退避 `1s/5s/30s/2m/5m`，即 1 次初始 + 5 次重试；仍失败记 ERROR 放弃（`attempts` 抬到上限之外）。
- **回调失败不影响部署结果**：唯一会传染的错误是写库失败，此时也只记日志。

### 7.8 对账（reconcile）

启动时一次 + 每 60s 一次，依据 **label** 而不是内存状态：

| Docker | DB | 动作 |
| --- | --- | --- |
| 有 `deeptalk.managed=1`，库里没有 | — | **收养**（M1 验收项），不补发历史事件 |
| running | 非 running | 以 Docker 为准修正 DB（不发事件） |
| exited(0) | running | 改 stopped + 发 `app.stopped(exit_zero)` |
| 不存在 | running/starting | 改 failed + 发 `app.crashed(container_gone)` |
| 重启次数 ≥ 阈值 | running | 判崩溃循环 → failed + `app.crashed(crash_loop)` |
| 无 `deeptalk.managed` | — | **完全忽略**，绝不碰别人的容器 |

启动时还会把遗留的 `building`/`starting` 收敛为 `failed`——否则应用会永远卡在中间态。

### 7.9 路径网关（`/apps/<app_id>`）

- 公网形态：`https://deeptalk.peon.top/apps/<app_id>/...`。nginx 只做 TLS 与一条
  `location /apps/`，反代到 **deepapps 主服务 `127.0.0.1:9823`**——页面与 API 共用
  同一个端口，由 deepapps 内部路由分发（API 走 `/v1/`，页面走 `/apps/`，互不冲突）。
- **为什么必须由 deepapps 转发**：应用容器在每用户网络 `dt-u<uid>` 里、不发布宿主端口，
  IP 由 Docker 分配且重建就变；宿主 nginx 既不在那些网络里，也不可能跟上这种变化。
- 路由：`/apps/<id>/<rest>` → `http://<容器IP>:<端口>/<rest>`，前缀剥掉，query 保留，
  `Host` 改写成容器地址，带 `X-Forwarded-Prefix`。
- `/apps/<id>`（无斜杠）返回 301 补斜杠——否则页面相对路径会解析到 `/apps/` 下，资源全 404。
- 解析结果缓存 10 秒（一个页面几十个资源请求，不能每次都查库 + inspect）；
  失败只缓存 1 秒，避免「修好了还要等」。
- 错误：应用不存在 404 `app_not_found`；未运行 503 `app_not_running`；
  容器不可达 502 `upstream_unreachable`。
- 边界：网关不占独立端口，**不碰 TLS/域名/限流**，那些仍在 nginx。

### 7.10 MCP 面（HTTP 端点 + stdio 调试）

- **唯一调用方是 deeptalk**，两者都是常驻服务，所以主传输是 **streamable HTTP**：
  `http://<deepapps>:9824/mcp`，随主服务启动（`mcp.listen`，默认 `127.0.0.1:9824`）。
  `deepapps mcp` 的 stdio 模式保留给本机排障。
- 与命令面分监听：命令面 :9823 是 REST，MCP :9824 是工具接口，独立开关与限流。
- 每个请求带 `X-Deepapps-Key` + `X-Deepapps-Owner`；owner **会话级绑定**，
  同一 owner 复用同一 Server 实例，不同 owner 隔离。
- 14 个工具，统一 `app_` 前缀。其中 `app_request` 是**应用通道**：在应用容器里执行一次
  HTTP 调用，让 agent 把「自己写的应用」当工具用（人看页面，AI 调接口）。
  只能打本 owner 的应用容器（不接受任意 URL），不跟随重定向，响应 1MB 上限、二进制转 base64。
- **通过 HTTP 调控制面**，不直接调 internal：白名单/限额/owner 隔离只在服务端实现一次，
  MCP 不能成为第二条绕过路径。
- owner 来自 `X-Deepapps-Owner` 请求头（stdio 模式来自 `DEEPAPPS_OWNER`），
  工具参数里**没有** owner 字段；MCP **不暴露** `base_image`。
- `app_deploy` 默认等待结果（轮询 build_id + 回取详情），返回 `success/status/container`；
  失败用**正常结果**（`success=false` + `log_tail`）而不是协议错误——模型要靠这些信息向用户解释。
- 删除必须 `confirm=true`，否则在 MCP 侧就拒绝且不发请求。
- 约束：stdio 下 **stdout 是协议通道**，日志只能写 stderr。

---

## 8. 代码约定

- 注释用中文；导出的类型、函数、关键分支必须说明**为什么**。
- 控制器只做四件事：绑定、格式校验、调 internal、写响应。业务判断一律在 `internal`。
- `model.go` 只放：GORM 结构体、`Migrate`、`dal*` 数据访问函数、模块级错误变量。
- 部分更新一律传字段 map（`dalUpdate`），**不要整行 `Save`**：会覆盖别人刚写的列。
- 错误用哨兵值（`ErrNotFound` 等），控制器按 `errors.Is` 映射成稳定字符串错误码。
- 响应：成功直接返回资源对象；失败统一 `{code, msg}`（`code` 是稳定字符串）。
- 不允许把 Docker SDK 类型泄漏到 `internal/docker` 之外。
- 不引入新依赖除非必要；已在用的不要随手升级。

---

## 9. 已知坑（都踩过，别再踩）

| 坑 | 后果 | 正确做法 |
| --- | --- | --- |
| SQLite 多连接并发写 | `database is locked (SQLITE_BUSY)` | `SetMaxOpenConns(1)`，事件发布对 BUSY 再退避重试 |
| 构建失败只更新 builds 表 | 应用永久停在 `building`，start/stop 全被拒 | `build.OnBuilt.BuildFailed` 回调把 app 收敛为 `failed` |
| 裁剪只依赖 `builds.image` 列 | 该列为空时源码删了镜像没删，磁盘慢慢涨 | 为空时按 `deepapps/<app>:r<N>` 推导 |
| 用「先读后写」做状态迁移 | 并发重复触发产生两个构建 | 条件更新 `WHERE status = ?` + `UNIQUE(app_id, revision)` |
| 容器内跑 deepapps + 默认 bridge | 连不上应用容器 IP，健康检查全超时 | `network_mode: host`，监听回环 |
| daemon 连不上只报 500 | 调用方无法区分「可重试」与「真错误」 | 用 `client.IsErrConnectionFailed` 归一成 `docker_unavailable`（502） |
| 同一个 `bash -c` 里 `pkill -f <模式>` | 连自己一起杀 | 用脚本文件或按 PID 杀 |
| 固定端口跑本地冒烟 | 撞上上次没退干净的进程，请求打到旧实例 | 随机挑空闲端口 |
| 健康检查探测自身可能 5xx | 放流量进去把错误暴露给用户 | 判据是「TCP 通 且 HTTP < 500」 |
| `npm ci` 没有 lock 文件 | COPY/构建直接失败 | 模板用 `package*.json` 静态前缀通配 |
| 把 socket 目录给应用容器挂载 | 任意应用都能伪造部署事件 | `/run/dt` 只挂给 deeptalk 与 deepapps |
| 只把 Dockerfile 当构建上下文 | 镜像里只有 Dockerfile，页面全 404 **但健康检查能过**（404 < 500） | 上下文必须把源码目录一起打成 tar 流推给 daemon |
| Alpine 的 busybox 没有 httpd applet | 容器 exit 127 / `httpd: applet not found` | `apk add --no-cache busybox-extras`，CMD 用 `httpd` |
| 内部拆除旧容器用 10s 优雅停止 | 回滚/部署白等 10 秒（busybox 不响应 SIGTERM） | 内部拆除用 2s 短 grace；只有显式 `POST /stop` 用 10s |
| `/run/dt` 目录丢了执行位 | 容器内连 `stat` socket 都 Permission denied | 目录 `1777`（或共享组 `0770`）；socket 本身 `0666` 或 `0660`+共享组 |
| MCP 往 stdout 打日志 | 客户端解析不了 JSON-RPC，表现为「连上了但没反应」 | stdio 模式下日志一律 stderr |
| `map[string]any` 里塞 `json.RawMessage` | 输出变成 base64，模型看不懂 | 先 `json.Unmarshal` 成 `any` 再放进结果 |
| 用 `/healthz` 判断 MCP 能否连上 | daemon 不可用时返回 503，启动日志天天误报「控制面不可达」 | 探活把 503 也算「HTTP 可达」 |
| 路径托管的 `/apps/<id>` 不补斜杠 | 页面相对路径解析到 `/apps/` 下，CSS/JS 全部 404 | 在解析后端**之前**先 301 补斜杠 |
| 网关每个资源请求都解析一次 | 一个页面几十次 DB 查询 + docker inspect，明显拖慢 | 解析结果缓存 10s，失败缓存 1s |
| 给页面单独开一个端口 | 多一处暴露面、多一处要配的 nginx upstream | `/apps/` 挂在主服务同一端口，内部路由分发 |
| 去掉 `DEEPAPPS_ENV` 或改配置后没注意 | `app-prod.yaml` 不加载，回退 app.yaml 的 `0.0.0.0:9823`，**把持有 docker.sock 的控制面暴露到网络** | `prepare/Validate` 在 prod 强制校验回环地址；compose 显式传 `DEEPAPPS_ENV` |
| 镜像里用 `ENV` 写死配置 | 环境变量优先级最高，`app.yaml` 改了也不生效，还很难发现 | 镜像只留 `TZ`；配置一律进 `configs/app*.yaml` |

---

## 10. 维护规则

触发条件（任意一条就更新本文件）：新增/删除包或路由、改变数据流或状态机、
改变构建与部署命令、新踩到并修好的坑、新增配置项或环境变量。

写法：**事实、可执行、简短**。过时内容立即删除，不做考古。

提交信息用 Conventional Commits：`feat(app): …` / `fix(docker): …` / `docs(agents): …`，
正文写「为什么」，不要只写「改了什么」。

---

## 11. 文档索引

- `SPEC_v1.0.0.md` — 命令面/事件面契约：错误码、状态机、DDL、保留策略、安全边界、依赖清单
- `SPEC_v1.1.0.md` — **MCP 面契约**：13 个工具、错误传递、owner 与白名单边界、客户端接入
- `SPEC.md` — 契约索引与版本记录
- `README.md` — 快速上手
- `INSTALL.md` — 部署手册（目标机初始化、GHCR、回滚、与 deeptalk 的对接）
- `configs/app.yaml` — 全部配置项与注释
