# deepapps 接口契约 · SPEC v1.0.0

> 状态：**待确认**（尚未开始实现，确认后从 M1 起步）
> 适用范围：v1.0.0（里程碑 M1–M4）
> 本文档是 deepapps 与 deeptalk 之间的**唯一契约**。改接口必须先改本文件。
> 目录结构、依赖清单、状态机、错误码、保留策略、安全边界都在本文内，不另立文档。

---

## 目录

- [0. 全局约定](#0-全局约定)
- [1. 错误码字典](#1-错误码字典)
- [2. 状态机](#2-状态机)
- [3. 命令面接口（deeptalk → deepapps，HTTP :9823）](#3-命令面接口deeptalk--deepappshttp-9823)
- [4. 事件面接口（deepapps → deeptalk，unix socket）](#4-事件面接口deepapps--deeptalkunix-socket)
- [5. 数据模型（SQLite）](#5-数据模型sqlite)
- [6. 运行时行为契约](#6-运行时行为契约)
- [7. 安全边界](#7-安全边界)
- [8. 目录结构与分层](#8-目录结构与分层)
- [9. 依赖清单](#9-依赖清单)
- [10. 配置项](#10-配置项)
- [11. 待确认事项](#11-待确认事项)
- [12. 里程碑验收与单测矩阵](#12-里程碑验收与单测矩阵)

---

## 0. 全局约定

### 0.1 角色与边界

| 角色 | 说明 |
| --- | --- |
| deeptalk | 唯一调用方，持有用户体系与公网入口，反向代理 `/app/<slug>/` |
| deepapps | 容器运行时管理器，**唯一**持有 `/var/run/docker.sock`，不面向终端用户 |
| 应用容器 | AI 生成的产物，跑在 `dt-u<uid>` 网络上，不发布宿主端口 |

deepapps **不做**：用户体系、登录鉴权（除调用方密钥）、计费、审计、对话、前端页面。
deepapps **不 import** deeptalk 的任何包，**不读** deeptalk 的数据库。

### 0.2 部署拓扑

```text
        公网
         │  https://deeptalk.peon.top/app/<slug>/
         ▼
   ┌───────────┐   反向代理（按容器名或 IP:port）
   │  deeptalk │ ───────────────┐
   └─────┬─────┘                │
         │ HTTP :9823           │
         │ X-Deepapps-Key       ▼
   ┌─────▼─────┐        ┌──────────────┐
   │  deepapps │───────▶│ 应用容器      │  dt-u<uid> 网络
   └─────┬─────┘        │ app-<ulid>   │  不发布宿主端口
         │              └──────────────┘
         │ unix socket /run/dt/internal.sock（事件回调，deeptalk 监听）
         ▼
   ┌───────────┐
   │  deeptalk │ /internal/appd/events
   └───────────┘

   deepapps ──▶ /var/run/docker.sock（唯一持有者，以 docker 组身份运行，非 root）
```

- deepapps 监听 `0.0.0.0:9823`，**只允许内网/本机访问**（生产由防火墙或 docker 网络隔离）。
- 事件回调**不走 TCP**：应用容器与 deepapps 同宿主，走 TCP 就能伪造事件。

### 0.3 标识符

| 标识 | 形态 | 生成方 | 说明 |
| --- | --- | --- | --- |
| `app_id` | `app_` + 26 位**小写** ULID | deepapps | 例 `app_01jgf8z3k4m5n6p7q8r9s0t1vw`；对调用方不透明，禁止解析 |
| `build_id` | `bld_` + 26 位小写 ULID | deepapps | 每一次 revision 构建一条 |
| `event_id` | `evt_` + 26 位小写 ULID | deepapps | 全局唯一，deeptalk 用它去重 |
| `owner` | uint64 | deeptalk | 用户 ID，来自 `X-Deepapps-Owner` 头 |
| `revision` | uint32，从 1 递增 | deepapps | **每 app 独立**；源码目录与镜像共用同一编号 |
| `slug` | `^[a-z0-9][a-z0-9-]{0,31}$` | 调用方或 deepapps | 公网 URL 片段，**全局唯一** |

**为什么 ID 用小写 ULID**：ULID 单调递增可按时间排序；小写是因为 Docker 的镜像名/容器名/卷名**不接受大写**，小写 ID 可以直接拼进 `deepapps/<app_id>:r<N>`、`app-<suffix>`、`dta-<suffix>`，不需要二次转义。

### 0.4 时间与数值

- 数据库一律存 **UTC**；出参统一序列化为 **RFC3339 + 配置时区**（默认 `Asia/Shanghai`），例 `2026-12-08T10:20:31+08:00`。
- 时长出参单位 **毫秒**（字段名以 `_ms` 结尾）或 **秒**（以 `_seconds` 结尾），不在同一字段混用。
- 字节出参单位 **字节**（`_bytes`）。
- 浮点 `cpu` 保留两位小数（`0.50` = 半个核）。

### 0.5 统一错误信封

**成功**返回 `2xx` + 资源对象本身（无信封）。**失败**一律返回 `{code, msg}` 且 HTTP 状态与 `code` 一一对应：

```json
{ "code": "image_gone", "msg": "镜像 deepapps/app_01j...:r3 已被裁剪，请从源码重新构建" }
```

```go
// 失败信封：code 是稳定字符串常量，调用方按它分支，不要解析 msg 文案。
type ErrorEnvelope struct {
    Code string `json:"code"` // 错误码，见第 1 节
    Msg  string `json:"msg"`  // 人可读说明（中文），仅供日志与排障，不保证稳定
}
```

**为什么不套 `{code,msg,data}`**：这是机器对机器的控制面，不是浏览器接口。成功路径直接给资源，调用方少剥一层；错误路径必须能按 `code` 精确分支，所以保留稳定错误码。deeptalk 的 `{code,msg,data}` 信封是给它自己前端用的，两者互不影响。

### 0.6 鉴权

| 项 | 约定 |
| --- | --- |
| 请求头 | `X-Deepapps-Key: <32 字节随机密钥>` |
| 比较方式 | `subtle.ConstantTimeCompare`，定长时间比较，防时序侧信道 |
| 失败返回 | `401 {"code":"unauthorized"}`，不提示「密钥错误」还是「缺失」 |
| 所属人 | 请求头 `X-Deepapps-Owner: <uint64>`，**除 `/v1/reconcile` 外全部必填** |
| 越权语义 | 访问他人 app 返回 `404 app_not_found`（**不是 403**，避免泄漏 app 是否存在） |
| 密钥来源 | 配置 `app.api_key`，生产**必须**由环境变量 `DEEPAPPS_API_KEY` 覆盖 |

密钥由部署时生成（`openssl rand -hex 32`），deeptalk 与 deepapps 各持一份，不入库、不进日志。

### 0.7 请求大小与超时矩阵

| 接口 | 请求体上限 | 服务端处理超时 | 备注 |
| --- | --- | --- | --- |
| `POST /v1/apps` | 16KB | 5s | JSON |
| `PUT /v1/apps/:id/source` | 40MB（含 tar 头） | 120s | 流式落盘，边写边校验 |
| `POST /v1/apps/:id/build` | 1KB | 5s | 只入队，立即返回 |
| `POST /v1/apps/:id/{start,stop,restart}` | 1KB | 90s | 含健康检查（最长 60s） |
| `POST /v1/apps/:id/rollback` | 1KB | 90s | 同上 |
| `DELETE /v1/apps/:id` | 0 | 120s | 停容器 + 删卷 + 删镜像 + 删目录 |
| `GET /v1/apps` | 0 | 30s | 实时状态最多等 5s，超时降级为 `unknown` |
| `GET /v1/apps/:id` | 0 | 15s | 含一次 stats 采样（2s 超时） |
| `GET /v1/apps/:id/logs` | 0 | 15s | 读容器日志尾部 |
| `GET .../builds/:bid` | 0 | 5s | 只读库 |
| `POST /v1/reconcile` | 0 | 180s | 全量对齐，可与周期任务并发（内部串行化） |

### 0.8 幂等、并发与重试

- **幂等**：`start` / `stop` / `restart` 是幂等的（目标状态已达成就返回 200 和当前状态）；`build` 对「同 revision 正在构建」返回**已存在**的 `build_id`（202），不重复入队。
- **非幂等**：`PUT /v1/apps/:id/source` 每调用一次生成**新 revision**。调用方**不得盲目重试**上传。
- **DELETE 幂等语义**：已删除的 app 再删返回 `404 app_not_found`，调用方把 404 当成功处理。
- **单 app 串行**：deepapps 内部对同一 `app_id` 的操作加**进程内键控锁**，并配合 DB 条件更新（`UPDATE ... WHERE status = ?`）防止交叉；不依赖内存状态做正确性保证（重启后以 DB + label 为准）。
- **进程崩溃恢复**：`status = building / starting` 在启动时一律被视为**中断状态**，由启动 reconcile 收敛为 `failed`（`last_error = "interrupted by restart"`），避免卡在中间态。

---

## 1. 错误码字典

| `code` | HTTP | 语义 | 触发条件 | 调用方处理建议 |
| --- | --- | --- | --- | --- |
| `unauthorized` | 401 | 密钥缺失或错误 | `X-Deepapps-Key` 不匹配 | 检查密钥配置，不要重试 |
| `invalid_argument` | 400 | 参数格式或取值非法 | JSON 解析失败、字段越界、`X-Deepapps-Owner` 缺失/非法、tar 解析失败、static 应用缺 `index.html` | 修正入参，不要原样重试 |
| `app_not_found` | 404 | 应用不存在或不属于该 owner | id 不存在 / owner 不匹配 / 已删除 | 从列表刷新；DELETE 时视为成功 |
| `build_not_found` | 404 | 构建记录不存在 | `build_id` 不存在或不属于该 app | 重新触发构建 |
| `invalid_state` | 409 | 当前状态不允许该操作 | 状态机拒绝（见第 2 节） | 按 `msg` 提示的处理路径重试 |
| `conflict` | 409 | 唯一约束冲突 | `slug` 已存在、同 owner 下 `name` 重名 | 换名或换 slug |
| `source_too_large` | 413 | 源码超限 | 请求体 > 40MB、单文件 > 40MB、解包总量 > 200MB、条目数 > 5000 | 减少产物后重传 |
| `image_gone` | 410 | 镜像已被裁剪 | 回滚/启动时镜像不存在 | **只能从源码重新构建**（rollback 无法用裁剪过的镜像） |
| `container_gone` | 410 | 容器不存在 | 需要读容器但容器已不存在（读日志） | 先 `start` 重建容器 |
| `base_image_denied` | 400 | 基础镜像不在白名单 | 调用方显式传入 `base_image` 且不在白名单或与 `kind` 不匹配 | 改用 `kind` 默认镜像 |
| `build_failed` | 500 | 构建**同步阶段**失败 | 生成 Dockerfile、准备上下文、提交 daemon 时报错 | 查看 `log`；异步构建失败不走这个码（见下） |
| `quota_exceeded` | 429 | 配额或并发超限 | 单 owner 应用数 > 上限、构建队列已满 | 稍后重试或先删应用 |
| `docker_unavailable` | 502 | Docker daemon 不可用或操作超时 | socket 连不上、`Ping` 失败、API 超时、容器/卷/镜像删除失败 | **可重试**；deepapps 会在 reconcile 时自愈 |
| `internal_error` | 500 | 未分类内部错误 | 数据库错误、未预期 panic（已 recovery） | 带上 request id 找 deepapps 排查 |

**关于 `build_failed`**：构建是异步的（`POST /build` 立即返回 202）。因此**异步阶段**的失败只体现在 `GET .../builds/:bid` 的 `status = "failed"` 与 `build.failed` 事件里，不产生 HTTP 错误码。`build_failed` 只用于「请求进来就失败」的同步阶段（准备上下文/提交 daemon 出错）。

**HTTP 状态码只用于粗分类**（成功/客户端错/服务端错），**分支判断必须看 `code`**。

---

## 2. 状态机

### 2.1 应用状态 `apps.status`

| 值 | 含义 | 容器是否存在 | 可被代理 |
| --- | --- | --- | --- |
| `stopped` | 未运行（新建后默认、被 stop、自行退出） | 可能保留（已退出） | 否 |
| `building` | 构建中（含排队） | 否（旧容器已停） | 否 |
| `starting` | 容器已起，健康检查中 | 是 | 否 |
| `running` | 健康检查通过 | 是 | 是 |
| `failed` | 构建失败 / 启动失败 / 崩溃循环 | 否或已停 | 否 |
| `recycled` | 被 TTL 或闲置回收 | 否（已删除） | 否 |

### 2.2 版本状态 `builds.status`（= revision 状态）

| 值 | 含义 |
| --- | --- |
| `submitted` | 源码已上传，等待构建（可能在队列里） |
| `building` | 构建中 |
| `built` | 构建成功，镜像可用，未运行 |
| `running` | 当前运行中的版本（**每个 app 最多一个**） |
| `failed` | 构建失败 / 启动失败 |
| `superseded` | 曾被运行，已被更新的版本取代（镜像可能仍在，供回滚） |

> `builds` 表一行 = 一个 revision = 一份源码目录 + 一个镜像 tag。三者编号天然对齐。

### 2.3 应用状态迁移

| 当前 | 触发 | 目标 | 守卫 / 说明 |
| --- | --- | --- | --- |
| — | `POST /v1/apps` | `stopped` | 纯 DB 操作，不触碰 Docker |
| `stopped` / `failed` / `recycled` | `POST .../build` | `building` | 必须存在 `submitted` 的 revision |
| `running` | `POST .../build` | `building` | 部署新版本：流水线内部先停旧容器 |
| `building` | 构建成功 | `starting` | 镜像已 tag |
| `building` | 构建失败 | `failed` | 写 `last_error`，发 `build.failed` |
| `starting` | 健康检查通过 | `running` | 写 `expires_at` / `last_access_at`，发 `app.started` |
| `starting` | 健康检查失败 | `failed` | 清理容器，发 `app.crashed(reason=health_check_failed)` |
| `running` | `POST .../stop` | `stopped` | 只 `docker stop`，保留容器（日志可查） |
| `running` | `POST .../start` | `running` | 幂等：返回当前状态，不重启 |
| `running` | `POST .../restart` | `running` | `docker restart`；容器不存在则重建 |
| `running` / `stopped` / `failed` / `recycled` | `POST .../rollback` | `starting` → `running` | 目标镜像必须存在，否则 `image_gone`；回滚本身也会起容器 |
| `running` | TTL 到期 / 闲置超时 | `recycled` | 停容器 + 删容器，发 `app.recycled` |
| `running` | 崩溃循环（10 分钟 ≥ 5 次重启） | `failed` | 停容器，发 `app.crashed(reason=crash_loop)` |
| `stopped` / `recycled` / `failed` | `POST .../start` | `starting` → `running` | 无镜像且无容器时 `image_gone` |
| 任意（非 `building`） | `DELETE /v1/apps/:id` | （行删除） | 发 `app.deleted` |
| `building` | `DELETE` | （取消后行删除） | 先从队列摘除或 cancel context，等 worker 退出（≤30s）再删（见 6.1） |

**非法迁移统一返回 `409 invalid_state`**，`msg` 说明当前状态与可行操作。

### 2.4 版本状态迁移

| 当前 | 触发 | 目标 | 守卫 |
| --- | --- | --- | --- |
| `submitted` | worker 取出 | `building` | 发 `build.started` |
| `building` | 构建成功 | `built` | 发 `build.succeeded` |
| `building` | 构建失败 | `failed` | 发 `build.failed` |
| `built` | 启动成功（成为当前版本） | `running` | 旧 `running` 行 → `superseded` |
| `running` | `stop` | `built` | 镜像保留 |
| `running` | 新版本启动成功 | `superseded` | — |
| `running` | 崩溃循环 | `failed` | — |
| `built` / `superseded` | `rollback` 到该版本 | `running` | 镜像存在，否则 `image_gone` |
| `failed` | `POST .../build {"revision":N}` | `building` | 源码目录仍存在 |
| 任意 | `DELETE` app | （行删除） | — |

**约束**：`UNIQUE(app_id, revision)`；同一 app 中 `status = 'running'` 的行**至多一条**，由数据库条件更新 + 事务保证。

### 2.5 数据库状态与容器真实状态（drift）

真实状态**永远以 Docker 为准**，DB 是可重建的索引：

| Docker | DB 记录 | reconcile 动作 |
| --- | --- | --- |
| 容器 running | `running` | 无动作 |
| 容器 running | `stopped` / `failed` | 修正 DB 为 `running`，**不补发事件**（避免事件风暴），只记日志 |
| 容器 exited(0) | `running` | 修正为 `stopped`，发 `app.stopped(reason=exit_zero)` |
| 容器 exited(≠0) 且重启次数 < 阈值 | `running` | 交给 Docker 重启策略；不发事件 |
| 容器 exited(≠0) 且 10 分钟 ≥ 5 次重启 | `running` | 停容器 → `failed`，发 `app.crashed(reason=crash_loop)` |
| 容器不存在 | `running` / `starting` | → `failed`，`last_error=container_gone`，发 `app.crashed(reason=container_gone)` |
| 容器不存在 | `stopped` | 无动作（stop 保留容器，缺失说明被外部删除，留待下次 start 重建） |
| 带 label 但 DB 无记录 | — | **收养**：插入 apps 行（M1 验收项），不补发历史事件 |
| 无 `deeptalk.managed` label | — | **完全忽略**，绝不触碰外部容器 |

### 2.6 部署时序（`POST /v1/apps/:id/build`）

```mermaid
sequenceDiagram
    participant DT as deeptalk
    participant DA as deepapps
    participant DK as dockerd
    participant EV as 事件回调

    DT->>DA: POST /v1/apps/:id/build
    DA->>DA: 建 builds 行(status=submitted)<br/>app.status=building
    DA-->>DT: 202 {build_id, revision}
    Note over DA: 入队（全局2 / 单用户1）
    DA->>EV: build.started
    DA->>DK: ImageBuild（tar 流上下文）
    DK-->>DA: 构建日志流
    alt 构建失败
        DA->>DA: builds.status=failed<br/>app.status=failed
        DA->>EV: build.failed（log_tail ≤4KB）
        DA->>DA: 裁剪保留集合
    else 构建成功
        DA->>DA: builds.status=built
        DA->>EV: build.succeeded
        DA->>DK: stop+remove 旧容器
        DA->>DK: create+start 新容器（硬化参数）
        DA->>DA: app.status=starting
        DA->>DA: 健康检查（≤60s）
        alt 健康检查失败
            DA->>DK: stop+remove 新容器
            DA->>DA: app.status=failed<br/>builds.status=failed
            DA->>EV: app.crashed(reason=health_check_failed)
        else 健康检查通过
            DA->>DA: app.status=running<br/>revision=running<br/>expires_at=now+ttl
            DA->>EV: app.started(health=ok, startup_ms)
            DA->>DA: 裁剪保留集合
        end
    end
```

---

## 3. 命令面接口（deeptalk → deepapps，HTTP :9823）

> 统一前缀 `/v1`；所有接口都需要 `X-Deepapps-Key`，除 `POST /v1/reconcile` 外都需要 `X-Deepapps-Owner`。
> `Content-Type: application/json`（源码上传除外）。

### 3.1 创建应用

- **接口说明**：登记一个应用记录（容量、限制、形态）。**只写库**，不建网络、不拉镜像、不起容器——Docker 不可用时也能建。
- **接口地址**：`POST /v1/apps`
- **接口域**：命令面 / 应用管理

**Request Body**

| 字段 | 类型 | 必填 | 默认 | 取值 / 校验 |
| --- | --- | --- | --- | --- |
| `name` | string | 是 | — | 1–48 字符，同 owner 下唯一 |
| `slug` | string | 否 | 由 name 派生 | `^[a-z0-9][a-z0-9-]{0,31}$`，全局唯一 |
| `kind` | string | 是 | — | `static` / `node` / `python` / `go` |
| `base_image` | string | 否 | 由 kind 决定 | 白名单内且与 kind 匹配，否则 `base_image_denied` |
| `port` | int | 否 | `8080` | 1024–65535（非 root 不能绑 <1024） |
| `memory_mb` | int | 否 | `128` | 32–2048 |
| `cpu` | float | 否 | `0.5` | 0.05–4.00，两位小数 |
| `ttl_seconds` | int | 否 | `3600` | 60–604800；`0` = 永不过期（仍受闲置回收约束） |

```json
{ "name": "待办清单", "kind": "static", "memory_mb": 128, "cpu": 0.5, "ttl_seconds": 3600 }
```

**Response `201`**

```json
{
  "id": "app_01jgf8z3k4m5n6p7q8r9s0t1vw",
  "owner": 42,
  "name": "待办清单",
  "slug": "todo",
  "kind": "static",
  "status": "stopped",
  "revision": 0,
  "image": "",
  "container_name": "app-01jgf8z3k4m5n6p7q8r9s0t1vw",
  "port": 8080,
  "memory_mb": 128,
  "cpu": 0.5,
  "ttl_seconds": 3600,
  "expires_at": null,
  "last_access_at": null,
  "last_error": "",
  "created_at": "2026-12-08T10:20:31+08:00",
  "updated_at": "2026-12-08T10:20:31+08:00"
}
```

| 出参字段 | 说明 |
| --- | --- |
| `id` | app 主键（`app_` + ULID） |
| `owner` | 属主用户 ID |
| `name` | 展示名 |
| `slug` | URL 片段 |
| `kind` | 应用形态，决定 Dockerfile 模板 |
| `status` | 见 2.1，新建为 `stopped` |
| `revision` | 当前版本号，新建为 0 |
| `image` | 当前版本镜像名，新建为空 |
| `container_name` | 容器名（`app-<ULID>`），创建时即固定 |
| `port` | 容器内监听端口 |
| `memory_mb` / `cpu` | 资源限制，运行时落到 `--memory` / `--cpus` |
| `ttl_seconds` | TTL 秒数，0 表示不过期 |
| `expires_at` | 到期时刻，未运行为 `null` |
| `last_access_at` | 最近一次观测到活动（见 6.7） |
| `last_error` | 最近一次失败原因（人可读） |

**错误**：`unauthorized`、`invalid_argument`、`conflict`、`quota_exceeded`（owner 应用数 > 上限）、`base_image_denied`。

**副作用**：写 `apps` 行。**不产生事件**（创建不是用户可见状态变化）。

---

### 3.2 上传源码

- **接口说明**：上传一份源码 tar，落盘为一个**新 revision**。每次调用都分配新 revision（不覆盖、不幂等）。
- **接口地址**：`PUT /v1/apps/:id/source`
- **接口域**：命令面 / 源码
- **Content-Type**：`application/x-tar` 或 `application/octet-stream`（body 为 tar 流，非 multipart）

**Path 参数**

| 参数 | 说明 |
| --- | --- |
| `id` | app_id，必须属于 `X-Deepapps-Owner` |

**Request Body**：tar 流。**不接受** `Dockerfile`（传输了也忽略——Dockerfile 由 deepapps 生成，这是白名单的落地方式）。

**落盘与校验规则**

1. 请求体上限 40MB（`http.MaxBytesReader`），超限立即 `413 source_too_large`；
2. 条目数 ≤ 5000，单文件 ≤ 40MB，解包总量 ≤ 200MB，路径长度 ≤ 512；
3. **丢弃**绝对路径、含 `..` 的路径、符号链接、硬链接、设备/管道/socket；
4. 保留普通文件与目录，权限只保留 `0755`（可执行）与 `0644`，其余归一到 `0644`；
5. 写到 `<data_dir>/src/<app_id>/.tmp-<ulid>/`，**校验全通过后原子 rename** 到 `r<revision>/`，半途失败不留脏目录；
6. **`kind` 必需文件校验**（缺任一 → `400 invalid_argument`，**在上传阶段就失败**，不留到构建期）：
   `static` → `index.html`（根目录）；`node` → `package.json`；`python` → `requirements.txt` 或 `app.py`；`go` → `go.mod`；
7. 空 tar（0 个文件）→ `400 invalid_argument`。

**Response `200`**

```json
{ "app_id": "app_01j...", "revision": 3, "source_bytes": 12345, "file_count": 42, "status": "submitted" }
```

| 出参字段 | 说明 |
| --- | --- |
| `revision` | 新分配的版本号（= 上一版本 + 1） |
| `source_bytes` | 实际写入的字节数（不含 tar 头与填充） |
| `file_count` | 实际写入的普通文件数（被丢弃的条目不计） |
| `status` | 固定 `submitted`，等待 `POST /build` |

**错误**：`unauthorized`、`invalid_argument`、`app_not_found`、`source_too_large`、`internal_error`。

**并发**：同一 app 的 revision 分配在**事务**内 `SELECT MAX(revision)+1` 后插入，`UNIQUE(app_id, revision)` 冲突即重试（≤5 次）。

**副作用**：新增 `builds` 行（`status=submitted`）+ 源码目录。**不产生事件**（`build.started` 在真正开始构建时发）。

---

### 3.3 触发构建（部署）

- **接口说明**：把某个待构建 revision 交给 worker，**异步执行完整部署流水线**：构建 → 打 tag → 停旧容器 → 起新容器 → 健康检查 → 裁剪。立即返回 `build_id`。
- **接口地址**：`POST /v1/apps/:id/build`
- **接口域**：命令面 / 构建

**Request Body**（可选，缺省 `{}`）

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `revision` | uint32 | 否 | 指定要构建的 revision；缺省取该 app **最新**的 `submitted`/`failed` revision（用于失败重试） |

```json
{ "revision": 3 }
```

**Response `202`**

```json
{ "build_id": "bld_01j...", "app_id": "app_01j...", "revision": 3, "status": "submitted", "queued": true }
```

| 出参字段 | 说明 |
| --- | --- |
| `build_id` | 本次构建任务 id，用于 `GET .../builds/:bid` |
| `revision` | 被构建的版本号 |
| `status` | `submitted`（排队中）或 `building`（已开始） |
| `queued` | `true` 表示还在队列里等待 worker |

**幂等**：同一 revision 已在 `building` 时，**返回同一个 `build_id`**（202），不重复入队。

**错误**：
- `409 invalid_state`：该 app 没有可构建的 revision（从未上传源码）；或指定 revision 已是 `built`/`running`（提示改用 `restart` 或 `rollback`，或用新源码重建）；
- `429 quota_exceeded`：构建队列已满（默认 64）；
- `500 build_failed`：同步阶段失败（源码目录缺失、生成 Dockerfile 失败）；
- `502 docker_unavailable`。

**副作用**：`app.status → building`；入队；异步产生 `build.*` 与 `app.*` 事件。

---

### 3.4 查询构建结果

- **接口说明**：查一次构建的状态与日志尾部。前端/调用方可轮询它代替等待。
- **接口地址**：`GET /v1/apps/:id/builds/:bid`
- **接口域**：命令面 / 构建

**Path 参数**：`id`（app_id）、`bid`（build_id）

**Response `200`**

```json
{
  "id": "bld_01j...",
  "app_id": "app_01j...",
  "revision": 3,
  "status": "built",
  "image": "deepapps/app_01j...:r3",
  "source_bytes": 12345,
  "log_tail": "Step 1/6 : FROM alpine:3.20\n...",
  "error": "",
  "started_at": "2026-12-08T10:20:31+08:00",
  "finished_at": "2026-12-08T10:20:34+08:00",
  "duration_ms": 3210,
  "created_at": "2026-12-08T10:20:20+08:00",
  "updated_at": "2026-12-08T10:20:34+08:00"
}
```

| 出参字段 | 说明 |
| --- | --- |
| `status` | 见 2.2 |
| `image` | 成功后写入的镜像名，失败为空 |
| `log_tail` | 构建日志**尾部**，落库上限 16KB（事件回调里再截到 4KB） |
| `error` | 失败原因（人可读），成功为空 |
| `started_at` / `finished_at` | 真正开始 / 结束时刻；排队期间 `started_at` 为 `null` |
| `duration_ms` | 构建耗时（毫秒），未结束为 0 |

**错误**：`unauthorized`、`app_not_found`、`build_not_found`。

---

### 3.5 启动应用

- **接口说明**：把当前 revision 跑起来。容器已存在（被 stop）就 `docker start`（秒级）；不存在就按镜像重建。
- **接口地址**：`POST /v1/apps/:id/start`
- **接口域**：命令面 / 生命周期

**Response `200`**

```json
{
  "app_id": "app_01j...",
  "status": "running",
  "revision": 3,
  "container": { "name": "app-01j...", "port": 8080, "ip": "172.28.0.5", "state": "running" },
  "startup_ms": 1240
}
```

**错误**：`unauthorized`、`app_not_found`、`409 invalid_state`（`building` 中）、`410 image_gone`（镜像已被裁剪且容器也不存在）、`502 docker_unavailable`。

**幂等**：已 `running` → 200 返回当前状态，**不重启**。

**副作用**：`status → starting → running`；`expires_at = now + ttl_seconds`（`ttl_seconds=0` 则保持 `null`）；`last_access_at = now`；发 `app.started`；触发保留裁剪。

---

### 3.6 停止应用

- **接口说明**：停止容器。**保留容器**（日志可查、start 秒级恢复），不删除。
- **接口地址**：`POST /v1/apps/:id/stop`
- **接口域**：命令面 / 生命周期

**Response `200`**

```json
{ "app_id": "app_01j...", "status": "stopped", "revision": 3, "stopped_at": "2026-12-08T10:25:00+08:00" }
```

**错误**：`unauthorized`、`app_not_found`、`409 invalid_state`（`building` 中）、`502 docker_unavailable`。

**幂等**：已 `stopped` / 容器不存在 → 200，并顺手把 DB 修正为 `stopped`（**不报** `container_gone`）。

**副作用**：`status → stopped`；当前 revision `running → built`；清空 `expires_at`；发 `app.stopped`。

---

### 3.7 重启应用

- **接口说明**：重启当前容器（不重新构建）。容器不存在时等价于 `start`。
- **接口地址**：`POST /v1/apps/:id/restart`
- **接口域**：命令面 / 生命周期

**Response `200`**

```json
{
  "app_id": "app_01j...", "status": "running", "revision": 3,
  "container": { "name": "app-01j...", "port": 8080, "ip": "172.28.0.5", "state": "running" },
  "restart_count": 4, "startup_ms": 980
}
```

**错误**：`unauthorized`、`app_not_found`、`409 invalid_state`（`building`）、`410 image_gone`（容器不存在且镜像已裁剪）、`502 docker_unavailable`。

**副作用**：重置 `expires_at`；`last_access_at = now`；发 `app.started`（`detail.restart=true`）。

---

### 3.8 回滚

- **接口说明**：用**历史镜像**秒级切回旧版本，**不重新构建**、不改源码。
- **接口地址**：`POST /v1/apps/:id/rollback`
- **接口域**：命令面 / 版本

**Request Body**

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `revision` | uint32 | 是 | 目标版本号，必须是该 app 已构建过的 revision |

```json
{ "revision": 2 }
```

**Response `200`**

```json
{
  "app_id": "app_01j...", "status": "running", "revision": 2, "previous_revision": 3,
  "image": "deepapps/app_01j...:r2", "rollback": true, "startup_ms": 870
}
```

**错误**：
- `400 invalid_argument`：`revision` ≤ 0 或没有这条构建记录；
- `409 invalid_state`：目标版本从未构建成功（`submitted`/`building`/`failed`）；
- `410 image_gone`：镜像已被裁剪 —— **提示只能从源码重建**（这是保留策略的直接后果）；
- `502 docker_unavailable`。

**副作用**：停旧容器 → 用目标镜像重建容器 → 健康检查；`apps.revision` 改为目标版本；原 `running` 行 `→ superseded`，目标行 `→ running`；重置 `expires_at`；发 `app.started`（`detail.rollback=true`）；触发裁剪。

**注意**：回滚**不会**回滚源码目录。源码仍按版本号保留，`r2/r3` 都在，随时可再切。

---

### 3.9 删除应用

- **接口说明**：彻底删除：停容器 → 删容器 → 删卷 → 删该 app 全部镜像 → 删源码目录 → 删库记录。
- **接口地址**：`DELETE /v1/apps/:id`
- **接口域**：命令面 / 应用管理

**Response `200`**

```json
{ "id": "app_01j...", "deleted": true, "removed": { "containers": 1, "volumes": 1, "images": 4, "source_dirs": 4 } }
```

| 出参字段 | 说明 |
| --- | --- |
| `removed` | 各类资源实际删除数量，便于调用方核对 |

**错误**：`unauthorized`、`404 app_not_found`（含重复删除）、`502 docker_unavailable`（容器/卷/镜像删除失败，此时 **DB 行保留**、`status=failed`、`last_error` 记录原因，可重试）。

**幂等**：重复删除返回 `404`（调用方当成功处理）。

**副作用**：库中 `apps` + `builds` 行**硬删除**；`events` 行保留（投递记账/排障用，不视为审计）；发 `app.deleted`（在行删除**之前**入 outbox）。

---

### 3.10 应用列表

- **接口说明**：列出某 owner 的应用，并附带**真实**容器状态。
- **接口地址**：`GET /v1/apps?owner=42&status=&limit=&offset=`
- **接口域**：命令面 / 查询

**Query 参数**

| 参数 | 类型 | 必填 | 默认 | 说明 |
| --- | --- | --- | --- | --- |
| `owner` | uint64 | 是 | — | 必须与 `X-Deepapps-Owner` 一致，否则 404 |
| `status` | string | 否 | 空 | 逗号分隔过滤，如 `running,stopped` |
| `limit` | int | 否 | 50 | 1–200 |
| `offset` | int | 否 | 0 | 分页偏移 |

**Response `200`**

```json
{
  "owner": 42,
  "total": 12,
  "items": [
    {
      "id": "app_01j...", "name": "待办清单", "slug": "todo", "kind": "static",
      "status": "running", "revision": 3, "image": "deepapps/app_01j...:r3",
      "port": 8080, "expires_at": "2026-12-08T11:20:31+08:00",
      "last_access_at": "2026-12-08T10:20:31+08:00",
      "container": {
        "name": "app-01j...", "id": "3f2a...", "state": "running",
        "health": "ok", "ip": "172.28.0.5", "port": 8080,
        "started_at": "2026-12-08T10:20:31+08:00", "uptime_seconds": 312,
        "restart_count": 0, "exit_code": 0
      },
      "last_error": ""
    }
  ]
}
```

| 出参字段 | 说明 |
| --- | --- |
| `container.state` | `running` / `exited` / `created` / `paused` / `dead` / `unknown` |
| `container.health` | `ok`（本 app 最近一次健康检查）/ `unknown`（未检查过） |
| `container.ip` | 在 `dt-u<uid>` 网络内的地址；容器重建会变，调用方需刷新 |
| `container.uptime_seconds` | 已运行秒数，未运行 0 |

**降级**：Docker 不可用时**不报错**，整个列表照常返回，`container.state = "unknown"`，并发上限 8、每个 inspect 超时 3s，避免一个坏容器拖垮列表。

**错误**：`unauthorized`、`invalid_argument`。

---

### 3.11 应用详情

- **接口说明**：单个应用的全量状态：库字段 + 容器实况 + 资源占用 + 版本历史（供回滚选版）。
- **接口地址**：`GET /v1/apps/:id`
- **接口域**：命令面 / 查询

**Response `200`**

```json
{
  "app": { "id": "app_01j...", "owner": 42, "name": "待办清单", "slug": "todo", "kind": "static",
           "status": "running", "revision": 3, "image": "deepapps/app_01j...:r3", "port": 8080,
           "memory_mb": 128, "cpu": 0.5, "ttl_seconds": 3600,
           "expires_at": "2026-12-08T11:20:31+08:00", "last_access_at": "2026-12-08T10:20:31+08:00",
           "last_error": "", "created_at": "2026-12-08T10:00:00+08:00", "updated_at": "2026-12-08T10:20:31+08:00" },
  "container": { "name": "app-01j...", "id": "3f2a...", "state": "running", "ip": "172.28.0.5",
                 "port": 8080, "started_at": "2026-12-08T10:20:31+08:00", "uptime_seconds": 312,
                 "restart_count": 0, "exit_code": 0, "health": "ok" },
  "stats": { "cpu_percent": 1.7, "memory_bytes": 3145728, "memory_limit_bytes": 134217728,
             "net_rx_bytes": 40213, "net_tx_bytes": 88211, "pids": 3,
             "sampled_at": "2026-12-08T10:25:43+08:00" },
  "revisions": [
    { "revision": 3, "build_id": "bld_01j...", "status": "running",
      "image": "deepapps/app_01j...:r3", "image_present": true,
      "source_bytes": 12345, "built_at": "2026-12-08T10:20:34+08:00" },
    { "revision": 2, "build_id": "bld_01h...", "status": "superseded",
      "image": "deepapps/app_01j...:r2", "image_present": true,
      "source_bytes": 11901, "built_at": "2026-12-08T09:10:02+08:00" }
  ]
}
```

| 出参字段 | 说明 |
| --- | --- |
| `stats.cpu_percent` | 相对**单核**百分比（100 = 占满 1 核） |
| `stats.memory_bytes` | 当前内存占用（不含 page cache） |
| `stats.memory_limit_bytes` | = `memory_mb << 20` |
| `stats.net_rx_bytes` / `net_tx_bytes` | 容器网络累计收发，**闲置判定就靠它的增量**（见 6.7） |
| `revisions[].image_present` | 镜像是否还在（`false` 时该版本不可回滚，只能重建） |

`stats` 为 `null`：容器未运行或采样超时（2s）。详情接口**不因采样失败而报错**。

**错误**：`unauthorized`、`app_not_found`。

---

### 3.12 容器日志

- **接口说明**：读容器 stdout + stderr 的尾部（已解复用，按时间顺序合并）。
- **接口地址**：`GET /v1/apps/:id/logs?tail=200`
- **接口域**：命令面 / 排障

**Query 参数**

| 参数 | 类型 | 必填 | 默认 | 说明 |
| --- | --- | --- | --- | --- |
| `tail` | int | 否 | 200 | 行数，1–2000，超出自动截到边界 |

**Response `200`**

```json
{
  "app_id": "app_01j...",
  "container": "app-01j...",
  "tail": 200,
  "log": "2026-12-08T10:20:31Z listening on 8080\n...",
  "bytes": 4096,
  "truncated": false,
  "collected_at": "2026-12-08T10:25:43+08:00"
}
```

| 出参字段 | 说明 |
| --- | --- |
| `log` | 纯文本，行间以 `\n` 分隔；超过 256KB 时只留尾部，`truncated=true` |
| `bytes` | `log` 的字节数 |
| `truncated` | 是否因体积上限被截断 |

**错误**：`unauthorized`、`app_not_found`、`410 container_gone`（容器已被删除，例如被回收或从未启动）、`502 docker_unavailable`。

**说明**：**不提供 `follow`**（长连接会让 `http.Server.Shutdown` 卡住，且 deeptalk 轮询足够）。需要实时日志请调用方自行轮询。

---

### 3.13 强制对齐

- **接口说明**：立刻做一次全量对账（正常每 60s 自动一次）。用于排障与 M1 验收。
- **接口地址**：`POST /v1/reconcile`
- **接口域**：命令面 / 运维

**Response `200`**

```json
{
  "adopted": 1,
  "updated": 2,
  "missing": 1,
  "crashed": 1,
  "recycled": 2,
  "interrupted": 0,
  "networks_created": 0,
  "networks_removed": 1,
  "duration_ms": 187,
  "errors": []
}
```

| 出参字段 | 说明 |
| --- | --- |
| `adopted` | 收养的容器数（有 label、库中无记录） |
| `updated` | DB 状态被修正条数 |
| `missing` | 容器丢失被标记 failed 的条数 |
| `crashed` | 判定崩溃循环并处理条数 |
| `recycled` | 本轮 TTL/闲置回收条数 |
| `interrupted` | 启动时被收敛的中间态条数（`building`/`starting`） |
| `networks_created` / `networks_removed` | 网络增删数 |
| `errors` | 非致命错误文本数组（对账不会因单个容器失败而中断） |

**错误**：`unauthorized`、`502 docker_unavailable`（daemon 完全不可用）。

**并发**：与周期任务共用一把进程内锁，同时只有一个对账在跑；重复调用返回 `200` + `errors:["reconcile already running"]`。

---

## 4. 事件面接口（deepapps → deeptalk，unix socket）

### 4.1 传输与投递

| 项 | 约定 |
| --- | --- |
| 协议 | HTTP/1.1 over **unix domain socket** |
| 地址 | `/run/dt/internal.sock`（配置项 `event.socket`） |
| 请求 | `POST /internal/appd/events` |
| 请求头 | `Content-Type: application/json`、`X-Deepapps-Event-Id`、`X-Deepapps-Seq`、`X-Deepapps-Attempt`（第几次尝试，从 1 开始） |
| 成功判定 | HTTP `2xx`（不解析响应体） |
| 单次超时 | 5s |
| 为什么不走 TCP | 应用容器与 deepapps 同宿主，走 TCP 就能伪造事件；socket 靠文件权限收口 |

**权限**：socket 由 deeptalk 创建，`0660`，属组为 deeptalk 与 deepapps 共用的组（docker 组）。应用容器**不挂载**该目录。

### 4.2 事件信封

```json
{
  "event_id": "evt_01jgf9a1b2c3d4e5f6g7h8j9k0",
  "seq": 7,
  "type": "app.started",
  "app_id": "app_01jgf8z3k4m5n6p7q8r9s0t1vw",
  "owner": 42,
  "revision": 3,
  "at": "2026-12-08T10:20:31+08:00",
  "container": { "name": "app-01jgf8z3k4m5n6p7q8r9s0t1vw", "port": 8080 },
  "detail": { "health": "ok", "startup_ms": 1240 }
}
```

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `event_id` | string | `evt_` + ULID，全局唯一，**deeptalk 用它去重** |
| `seq` | int64 | **每 app 单调递增**，从 1 开始；同一 app 内严格唯一 |
| `type` | string | 见 4.3 |
| `app_id` | string | 应用 id |
| `owner` | uint64 | 属主，省得 deeptalk 再查一次归属 |
| `revision` | uint32 | 事件关联的版本号；应用级事件（如 `app.deleted`）为当前版本 |
| `at` | string | 事件产生时刻，RFC3339 + 配置时区 |
| `container` | object | `{name, port}`；与容器无关的事件（`build.*`）为 `null` |
| `detail` | object | 按类型定义，见 4.3；**总大小 ≤ 8KB**，`log_tail` 截到 **4KB** |

**不要在事件里拼公网 URL**：那是 deeptalk 的事。deepapps 只回容器名与端口。

### 4.3 事件类型与 `detail` 契约

| `type` | 触发点 | `detail` 字段 |
| --- | --- | --- |
| `build.started` | worker 真正开始构建 | `revision`, `build_id` |
| `build.succeeded` | 构建成功（镜像已 tag） | `revision`, `build_id`, `duration_ms`, `image`, `image_size_bytes` |
| `build.failed` | 构建失败 | `revision`, `build_id`, `duration_ms`, `log_tail`（≤4KB）, `reason` |
| `app.started` | 健康检查通过 | `revision`, `health`（固定 `ok`）, `startup_ms`, `restart`(bool), `rollback`(bool) |
| `app.stopped` | 主动停止 / 应用自行 `exit 0` | `revision`, `reason`（`requested` / `exit_zero`）, `exit_code` |
| `app.recycled` | TTL 或闲置回收 | `revision`, `reason`（`ttl_expired` / `idle_timeout`）, `uptime_seconds` |
| `app.crashed` | 崩溃 / 启动失败 / 容器丢失 | `revision`, `reason`（`crash_loop` / `health_check_failed` / `container_start_failed` / `container_gone`）, `exit_code`, `log_tail`（≤4KB，可空） |
| `app.deleted` | 删除应用 | `revision` |

**为什么启动失败也用 `app.crashed`**：事件类型集合是固定的 8 种，没有 `app.start_failed`。启动失败本质是「这一次运行没跑起来」，与「运行中崩了」对调用方是同一类处置（看 `reason` + 日志 + 决定是否回滚），所以复用同一类型并靠 `reason` 区分。

### 4.4 顺序与去重

- **`seq` 生成**：与事件入库同一事务，`SELECT COALESCE(MAX(seq),0)+1 FROM events WHERE app_id = ?` → `INSERT`，靠 `UNIQUE(app_id, seq)` 兜底冲突重试（≤5 次）。**进程重启后从库里续号**，不靠内存计数。
- **投递顺序**：**同一 app 内按 `seq` 串行投递**（前一条成功或最终放弃后才发下一条），不同 app 并行（≤4 个投递协程）。这样 deeptalk 即使不排序也能按到达顺序处理。
- **去重责任**：deepapps 保证 `event_id` 唯一 + `seq` 单调；**deeptalk 按 `event_id` 去重**（重试会重复到达）。
- **代价**：一次投递失败会把同 app 后续事件最多推迟约 8 分钟（5 次退避总和 456s）。这是显式取舍：宁可晚到、不要乱序。

### 4.5 重试与放弃

| 项 | 约定 |
| --- | --- |
| 首次投递 | 事件入库后立即投递（异步，不阻塞部署） |
| 失败退避 | 1s → 5s → 30s → 2m → 5m |
| 最多尝试 | **1 次初始 + 5 次重试 = 6 次**（对应上表 5 个退避间隔） |
| 放弃 | 仍是失败：记 `WARN` 日志（含 `event_id`/`seq`/`type`/最后一次错误），`delivered_at` 保持 `NULL`，投递记账保留供排障 |
| 进程重启 | 未投递事件在启动时被重新拾起（`delivered_at IS NULL AND next_attempt_at <= now`） |
| 与部署结果的关系 | **无关**。回调失败不回滚部署、不阻断流水线、不报错给调用方。 |

> 「最多 5 次」有两种读法（5 次总尝试 vs 5 次重试）。本契约取**5 次重试**，因为题目给了 5 个退避间隔；如口径要改，改 `event.retry_delays` 数组即可，无需改代码。

### 4.6 投递失败不影响部署（写清楚边界）

```go
// Publish 只做两件事：入库 outbox + 唤醒投递协程。它不等待投递结果。
// 因此部署流水线调用 Publish 永远不会因为回调失败而回滚或报错。
func (s *Service) Publish(ctx context.Context, ev *Event) error
```

唯一会「传染」的错误是**写库失败**（事件没有入 outbox）。此时：记 `ERROR` 日志、继续部署流程（部署结果优先），不返回错误给调用方。

---

## 5. 数据模型（SQLite）

### 5.1 DDL

> 生产**不使用 `AutoMigrate`**，用 `migrations/0001_init.sql`；`AutoMigrate` 只在测试与本地开发用。
> 时间列一律存 **UTC**（`DATETIME`），出参时再转配置时区。

```sql
-- 应用表：一行 = 一个 AI 应用
CREATE TABLE apps (
    id               TEXT    PRIMARY KEY,           -- app_ + 小写 ULID
    owner            INTEGER NOT NULL,              -- 属主用户 ID（deeptalk 的 users.id）
    name             TEXT    NOT NULL,              -- 展示名 1..48
    slug             TEXT    NOT NULL,              -- 公网 URL 片段，全局唯一
    kind             TEXT    NOT NULL,              -- static / node / python / go
    status           TEXT    NOT NULL,              -- 见 2.1
    revision         INTEGER NOT NULL DEFAULT 0,    -- 当前版本号，0 = 尚未上传源码
    image            TEXT    NOT NULL DEFAULT '',   -- 当前版本镜像名，空 = 无
    container_name   TEXT    NOT NULL DEFAULT '',   -- 容器名，创建时固定
    port             INTEGER NOT NULL DEFAULT 8080, -- 容器内监听端口
    memory_mb        INTEGER NOT NULL,              -- 内存上限（MB），落到 --memory
    cpu              REAL    NOT NULL,              -- CPU 上限（核），落到 --cpus
    ttl_seconds      INTEGER NOT NULL,              -- TTL 秒数，0 = 不过期
    expires_at       DATETIME,                      -- 到期时刻，未运行为 NULL
    last_access_at   DATETIME,                      -- 最近观测到活动的时刻
    last_error       TEXT    NOT NULL DEFAULT '',   -- 最近失败原因（人可读）
    created_at       DATETIME NOT NULL,
    updated_at       DATETIME NOT NULL
);

CREATE UNIQUE INDEX uk_apps_slug        ON apps(slug);
CREATE UNIQUE INDEX uk_apps_owner_name  ON apps(owner, name);
CREATE INDEX idx_apps_owner            ON apps(owner);
-- 回收扫描走这个索引：status=running 且 expires_at < now
CREATE INDEX idx_apps_status_expires   ON apps(status, expires_at);
CREATE INDEX idx_apps_container_name   ON apps(container_name);

-- 版本表：一行 = 一个 revision = 一份源码目录 + 一个镜像 tag
CREATE TABLE builds (
    id           TEXT     PRIMARY KEY,              -- bld_ + 小写 ULID
    app_id       TEXT     NOT NULL,                 -- 所属应用
    revision     INTEGER  NOT NULL,                 -- 版本号，同 app 内从 1 递增
    status       TEXT     NOT NULL,                 -- 见 2.2
    image        TEXT     NOT NULL DEFAULT '',      -- deepapps/<app_id>:r<N>
    source_bytes INTEGER  NOT NULL DEFAULT 0,       -- 源码字节数
    log_tail     TEXT     NOT NULL DEFAULT '',      -- 构建日志尾部（≤16KB）
    error        TEXT     NOT NULL DEFAULT '',      -- 失败原因（扩展字段）
    started_at   DATETIME,                          -- 开始构建时刻，排队为 NULL
    finished_at  DATETIME,                          -- 结束时刻
    created_at   DATETIME NOT NULL,                 -- 上传源码时刻（扩展字段）
    updated_at   DATETIME NOT NULL                  -- 扩展字段
);

CREATE UNIQUE INDEX uk_builds_app_rev ON builds(app_id, revision);
CREATE INDEX idx_builds_app           ON builds(app_id, revision DESC);
CREATE INDEX idx_builds_status        ON builds(status);

-- 事件 outbox：一行 = 一条待投递/已投递事件
CREATE TABLE events (
    id              TEXT    PRIMARY KEY,            -- evt_ + 小写 ULID（= event_id）
    app_id          TEXT    NOT NULL,               -- 所属应用
    seq             INTEGER NOT NULL,               -- 每 app 单调递增
    type            TEXT    NOT NULL,               -- 见 4.3
    payload         TEXT    NOT NULL,               -- 完整事件 JSON（含 detail）
    delivered_at    DATETIME,                       -- 投递成功时刻，NULL = 未投递
    attempts        INTEGER NOT NULL DEFAULT 0,     -- 已尝试次数
    last_error      TEXT    NOT NULL DEFAULT '',    -- 最后一次投递错误（扩展字段）
    next_attempt_at DATETIME,                       -- 下次可尝试时刻（扩展字段，重启续投用）
    created_at      DATETIME NOT NULL
);

CREATE UNIQUE INDEX uk_events_app_seq ON events(app_id, seq);
CREATE INDEX idx_events_pending       ON events(delivered_at, next_attempt_at);
CREATE INDEX idx_events_app           ON events(app_id, seq DESC);
```

**扩展字段说明**（相对需求给的字段清单）：`builds.error`、`builds.created_at`、`builds.updated_at`、`events.last_error`、`events.next_attempt_at`、`events.created_at`。理由：构建失败必须有原因可查；事件重试必须跨进程重启续投，`next_attempt_at` 与 `last_error` 是投递状态的落库形态。

### 5.2 字段映射（DB → 出参）

| DB 列 | 出参 | 变换 |
| --- | --- | --- |
| `apps.memory_mb` | `memory_mb` | 直传；运行时 `Memory = memory_mb << 20` |
| `apps.cpu` | `cpu` | `REAL`；运行时 `NanoCPUs = cpu * 1e9` |
| `apps.expires_at` | `expires_at` | UTC → RFC3339（配置时区），NULL 保持 `null` |
| `apps.status` | `status` | 直传（枚举见 2.1） |
| `builds.log_tail` | `log_tail` | 直传；事件里再截到 4096 字节 |
| `events.payload` | — | 库内 JSON 原文即回调 body，避免二次拼装产生偏差 |

### 5.3 `dal*` 函数清单（数据访问一律挂在 model 上）

```go
// apps
dalGetApp(ctx, db, id) (*App, error)                      // 不存在返回 ErrNotFound
dalGetAppForOwner(ctx, db, id, owner) (*App, error)       // 越权按不存在处理
dalListApps(ctx, db, owner, statuses, limit, offset) ([]App, int64, error)
dalCreateApp(ctx, db, *App) error
dalUpdateAppStatus(ctx, db, id, from, to, patch) (bool, error) // 条件更新，返回是否命中
dalUpdateAppAccess(ctx, db, id, at) error                 // 只更新 last_access_at/expires_at
dalDeleteApp(ctx, db, id) error
dalCountAppsByOwner(ctx, db, owner) (int64, error)
dalListRunningApps(ctx, db) ([]App, error)                // reconcile 用

// builds
dalNextRevision(ctx, tx, appID) (uint32, error)           // MAX(revision)+1
dalCreateBuild(ctx, db, *Build) error
dalGetBuild(ctx, db, appID, buildID) (*Build, error)
dalListBuilds(ctx, db, appID) ([]Build, error)            // 详情页版本历史
dalClaimPendingBuild(ctx, db, appID, revision) (bool, error) // submitted|failed -> building
dalFinishBuild(ctx, db, buildID, status, image, logTail, errMsg) error
dalSetRunningRevision(ctx, tx, appID, revision) error      // 旧 running -> superseded，新 -> running
dalProgressRevisions(ctx, tx, appID) (int64, error)        // 清理遗留 building

// events
dalNextSeq(ctx, tx, appID) (int64, error)
dalCreateEvent(ctx, db, *Event) error
dalListPendingEvents(ctx, db, now, limit) ([]Event, error) // delivered_at IS NULL
dalMarkDelivered(ctx, db, id, at) error
dalMarkAttempt(ctx, db, id, attempts, nextAt, lastErr) error
```

### 5.4 迁移

- `migrations/0001_init.sql`：上述建表语句（幂等：`CREATE TABLE IF NOT EXISTS`）。
- 启动时执行一次，记录到 `schema_migrations(version INTEGER PRIMARY KEY, applied_at DATETIME)`。
- SQLite 并发：连接串 `?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)`（`glebarez/sqlite` 语法）。WAL 下读不阻塞写，但**写者只有一个**，所以多步写操作（分配 revision、递增 seq、状态切换）必须放在事务内，并对 `database is locked` 做有限重试。

---

## 6. 运行时行为契约

### 6.1 构建流水线与并发

- **worker pool**：全局并发 **2**，单 owner 并发 **1**，队列容量 **64**（可配）。用一个固定大小的 worker 池 + 每个 owner 的「占用标记」，**不按任务开 goroutine**。
- **排队语义**：入队成功即返回 `202`；`queued=true` 表示未开始。同 owner 的第二个任务排队而不是报错。
- **队列满**：`429 quota_exceeded`（`msg` 提示稍后重试）。
- **单次构建超时**：600s（可配）；超时视为 `build_failed`，`reason=timeout`。
- **取消**：`DELETE` app 时，若该 app 有排队任务 → 直接从队列移除；若正在构建 → 取消 `context`（`ImageBuild` 的 HTTP 连接随之断开），等待 worker 退出（≤30s）再删资源。**不留下半成品容器**。
- **为什么不自动重试构建**：构建失败通常是源码或依赖问题，自动重试只会放大等待时间。由调用方决定是否重试（`POST /build` 带 `revision`）。

### 6.2 镜像与 Dockerfile 生成

镜像命名：`deepapps/<app_id>:r<revision>`（例 `deepapps/app_01jgf...:r3`）。

**基础镜像白名单**（`internal/app/limits.go` 中固化，**不可配置**）：

| kind | 基础镜像 | 说明 |
| --- | --- | --- |
| `static` | `alpine:3.20` + `busybox-extras` | busybox httpd（Alpine 拆包），镜像约 9MB，构建 2–4s |
| `node` | `node:22-alpine` | npm 生产依赖 |
| `python` | `python:3.12-alpine` | pip 依赖 |
| `go` | `golang:1.26-alpine`（构建阶段）+ `alpine:3.20`（运行阶段） | 多阶段，静态二进制 |

白名单只允许 **alpine 族**：`alpine:3.20`、`node:22-alpine`、`python:3.12-alpine`、`golang:1.26-alpine`（`golang` 仅用于构建阶段）。
**不引入 nginx**：静态应用统一用 alpine + busybox httpd，只有一条运行路径。
`debian:12-slim` 作为「需要 glibc 时」的预留项写在白名单里，但**没有任何 kind 映射到它**，因此显式传入会被判不匹配。

调用方显式传 `base_image` 时：必须命中白名单 **且** 属于该 kind 允许的镜像集合，否则 `base_image_denied`。
`FROM ubuntu` 这类直接拒绝（防用镜像当通用执行环境把磁盘撑满）。

**Dockerfile 模板（static）**

```dockerfile
# 由 deepapps 生成，不接受用户提供的 Dockerfile
FROM alpine:3.20
RUN addgroup -g 65532 app && adduser -u 65532 -G app -D -H app \
 && mkdir -p /app /data && chown app:app /data
WORKDIR /app
COPY . /app
USER 65532:65532
EXPOSE 8080
CMD ["busybox","httpd","-f","-p","8080","-h","/app"]
```

> SPA 约定用 **hash 路由**，所以 busybox 不需要任何 rewrite 规则。

**Dockerfile 模板（node）**

```dockerfile
FROM node:22-alpine
WORKDIR /app
COPY package*.json ./
RUN npm ci --omit=dev --no-audit --no-fund || npm install --omit=dev --no-audit --no-fund
COPY . /app
RUN mkdir -p /data && chown -R 1000:1000 /data
USER 1000:1000
ENV NODE_ENV=production PORT=8080
EXPOSE 8080
CMD ["npm","start"]
```

**Dockerfile 模板（python）**

```dockerfile
FROM python:3.12-alpine
WORKDIR /app
COPY requirements.txt ./
RUN pip install --no-cache-dir -r requirements.txt
COPY . /app
RUN mkdir -p /data && chown -R 65532:65532 /data
USER 65532:65532
ENV PYTHONUNBUFFERED=1 PORT=8080
EXPOSE 8080
CMD ["python","app.py"]
```

**Dockerfile 模板（go，多阶段）**

```dockerfile
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/app .
FROM alpine:3.20
WORKDIR /app
COPY --from=build /out/app /usr/local/bin/app
RUN mkdir -p /data && chown 65532:65532 /data
USER 65532:65532
ENV PORT=8080
EXPOSE 8080
CMD ["/usr/local/bin/app"]
```

**上下文传输**：deepapps 自己把源码目录打成 tar 流喂给 daemon（`POST /build`），**不传宿主机路径**——daemon 若在容器里跑，路径是宿主机语义，看不到 deepapps 的目录。`kind=go` 时给 `golang:1.26-alpine` 配 `GOFLAGS=-mod=mod`、`GOPROXY=https://goproxy.cn,direct`（构建期网络，可关闭）。

**必需文件在上传阶段就校验**（见 3.2 第 6 条），所以构建期不会因为「少了 `package.json`」这种问题失败；模板里用 `package*.json` / `go.*` 这类**静态前缀通配**，避免可选文件（`package-lock.json`、`go.sum`）缺失时 `COPY` 直接报错。

**构建期网络**：`build.network = bridge | none`。`none` 时只允许纯静态构建（无依赖安装），用于收紧安全面。

### 6.3 容器创建参数（硬化全表）

| 项 | 值 | 理由 |
| --- | --- | --- |
| `name` | `app-<ULID>` | 与 label 对应，便于人工排查 |
| `image` | `deepapps/<app_id>:r<N>` | 版本可追溯 |
| `NetworkMode` / `EndpointsConfig` | `dt-u<uid>` | 每用户独立网络，禁止跨账号互通 |
| `PublishAllPorts` / `PortBindings` | `false` / 空 | 不发布宿主端口，外部访问由 deeptalk 反代 |
| `--memory` | `memory_mb << 20` | 硬上限 |
| `MemorySwap` | 同 `Memory` | 禁 swap，避免 OOM 时拖垮宿主 |
| `--cpus` | `NanoCPUs = cpu * 1e9` | CPU 配额 |
| `--pids-limit` | `128` | 防 fork 炸弹 |
| `--cap-drop` | `["ALL"]` | 丢弃全部 capability |
| `--security-opt` | `["no-new-privileges:true"]` | 禁提权 |
| `User` | 镜像内非 root（`65532` / node 的 `1000`） | 不以 root 运行 |
| `Tmpfs` | `{"/tmp": "rw,noexec,nosuid,size=64m"}` | 可写临时目录，但不可执行 |
| `ReadonlyRootfs` | `false` | 保留写能力（源码目录可能被应用写）；只读根文件系统作为后续加固项（见 11） |
| `RestartPolicy` | `{"Name":"unless-stopped"}` | **崩溃重启由 Docker 指数退避**，deepapps 只负责观测与发事件 |
| `StopTimeout` | `10` | 优雅停止窗口 |
| `AutoRemove` | `false` | 需要保留容器读日志 |
| `Mounts` | 卷 `dta-<ULID>` → `/data` | 应用持久化数据；删 app 时一并删 |
| `Env` | `PORT=<port>`、`TZ=Asia/Shanghai`、`DT_APP_ID=<app_id>` | 应用按 `PORT` 监听 |
| `Labels` | 见 6.9 | 重启后按 label 对齐 |

**禁止项（代码里必须显式为零值，并有一行注释说明）**：`Privileged`、`NetworkMode=host`、`Binds`（挂载宿主目录）、`Devices`、`PidMode=host`、`IpcMode=host`、`UTSMode=host`、`CapAdd`。**没有开关、没有配置项、也不从调用方入参透传**。

### 6.4 网络

- 每用户一个 bridge 网络：**`dt-u<uid>`**（例 `dt-u42`）。网络名由 `internal/app/limits.go` 的 `NetworkName(owner)` 生成，**唯一入口**，禁止散落拼字符串。
- 首次启动时 `EnsureNetwork`：不存在则创建（`Driver=bridge`、`Labels{deeptalk.network=user, deeptalk.owner=<uid>}`、`EnableIPv6=false`）；已存在且 driver 不符 → 报错并记日志（不擅自重建）。
- **不允许**所有应用共用一个扁平网络（等于跨账号互通）。容器创建时若发现网络不存在 → 先创建再加入，失败则部署失败（`docker_unavailable`）。
- 用户最后一个应用被删除后，reconcile 会清理空的 `dt-u*` 网络（仅当该网络上没有任何容器）。
- 应用容器**只加入自己用户的网络**，不加 `bridge`、不加其他用户的网络。

### 6.5 健康检查

- 起容器后轮询：`GET http://<容器IP>:<port><health_path>`，`health_path` 默认 `/`。
- 判定：**能连上 且 HTTP 状态码 < 500** 即健康（404 也算活着——很多框架根路径不注册）。连接失败/超时继续重试。
- 间隔 500ms，总上限 60s（`runtime.health_timeout_seconds`）；`startup_ms` = 从 `create` 到首次健康的耗时。
- 失败：停容器 → 删容器 → `app.status=failed`（`last_error=health_check_failed`）→ `builds.status=failed` → 发 `app.crashed(reason=health_check_failed)`。
- **容器 IP 每次重建都会变**，所以健康检查与反代都必须**运行时现取**（`NetworkSettings.Networks["dt-u<uid>"].IPAddress`），不能缓存。
- **运行期不做周期健康检查**：避免 deepapps 自己的探测流量污染闲置判定（6.7），运行期状态改用 Docker 的容器状态判断。

### 6.6 保留策略与裁剪

**保留集合** = 「当前正在运行的 revision」∪「最近 3 个 revision（按 revision 号倒序）」。

```go
// RetainSet 计算保留集合。runningRevision 即使不在最近 3 个内也必须保留。
// 返回的 map 只读，调用方不得修改。
func RetainSet(revisions []uint32, runningRevision uint32, keep int) map[uint32]bool
```

| 规则 | 说明 |
| --- | --- |
| 触发时机 | 每次部署结束（**成功或失败都执行**）；删除 app 时全删 |
| 对象 | 源码目录 `src/<app_id>/r<N>/` 与镜像 `deepapps/<app_id>:r<N>` |
| 永不删除 | **正在运行的 revision**（即使它是最老的） |
| 失败处理 | 只记 `WARN` 日志，**不影响部署结果**、不返回错误 |
| 保留数量 | `recycle.retain_revisions`，默认 3 |
| 回滚后果 | 被裁掉的版本 `image_present=false`，回滚返回 `image_gone`，只能从源码重建 |

算法（伪代码）：

```text
keep = {runningRevision} ∪ {最近 keep 个 revision}
for each revision r in builds(app):
    if r.status == running: continue          # 双保险
    if keep[r]: continue
    removeDir(src/<app>/r<r>/)
    imageRemove(deepapps/<app>:r<r>)          # 不存在则忽略
```

**为什么「运行中」要单独判一次**：最近 3 个 revision 是「数字」维度，运行中可能是回滚回来的老数字。只按数字裁剪会把正在跑的镜像删掉（Docker 会留着已用镜像但 tag 会消失，回滚与重启都会踩坑）。

### 6.7 TTL 与闲置回收

| 维度 | 判定 | 说明 |
| --- | --- | --- |
| TTL | `expires_at <= now` | `expires_at = 启动成功时刻 + ttl_seconds`；`ttl_seconds=0` 则 `expires_at=NULL` |
| 闲置 | `now - last_access_at >= recycle.idle_seconds` | 默认 1800s；`0` 关闭闲置回收 |

- **`last_access_at` 的更新来源**（deepapps 不在数据链路里，只能近似观测）：
  1. `start` / `restart` / `rollback` 成功 → `now`；
  2. reconcile 每轮对运行中容器采样 `stats.net_rx_bytes + net_tx_bytes`，**相对上次采样有增长** → `now`（说明有外部访问，deeptalk 反代就属于这一类）。
- **为什么用流量增量**：deepapps 看不到 HTTP 请求，只看得到容器网卡计数；这是无侵入下唯一可信的信号。**局限**：完全没有流量的应用会被判闲置——这正是期望行为。
- 回收动作：`docker stop` → `docker remove` → 释放容器；`status=recycled`；清 `expires_at`；发 `app.recycled(reason)`。镜像与源码保留（受保留策略约束）。
- 扫描周期：`recycle.scan_interval_seconds`，默认 30s。
- **只回收 `status=running`** 的应用；`building` / `starting` 绝不回收（避免删掉正在部署的容器）。
- 回收后可以 `start` 复活（镜像在即可；镜像被裁剪 → `image_gone`）。

### 6.8 对齐（reconcile）

| 项 | 约定 |
| --- | --- |
| 触发 | 启动时一次；之后每 `reconcile.interval_seconds`（默认 60s）；`POST /v1/reconcile` 手动 |
| 依据 | Docker label + DB，**不依赖内存状态** |
| 收养 | 有 `deeptalk.managed=1` 但库中无记录 → 插入 apps 行（name 从 label `deeptalk.name` 或容器名派生，slug 冲突时加随机后缀），**不补发历史事件** |
| 忽略 | 没有 `deeptalk.managed` label 的容器**一律不碰** |
| 中断收敛 | 启动时把 `building` / `starting` 收敛为 `failed`（`last_error="interrupted by restart"`） |
| 网络 | 缺 `dt-u<uid>` 且该 owner 有 app → 创建；`dt-u*` 无容器且无 app → 删除 |
| 容错 | 单个容器 inspect 失败不影响整体；错误进返回值 `errors[]` |
| 并发 | 进程内单飞锁，重复调用直接返回提示 |

### 6.9 label 规范

| label | 值 | 用途 |
| --- | --- | --- |
| `deeptalk.managed` | `1` | **唯一开关**：没有它的容器 deepapps 绝不触碰 |
| `deeptalk.app` | `app_id` | 对齐主键 |
| `deeptalk.owner` | `uid` | 归属与网络校验 |
| `deeptalk.revision` | `N` | 版本对齐 |
| `deeptalk.slug` | `slug` | 收养时恢复业务字段 |
| `deeptalk.name` | `name` | 收养时恢复展示名 |
| `deeptalk.kind` | `kind` | 收养时恢复形态 |
| `deeptalk.port` | `8080` | 收养时恢复端口 |
| `deeptalk.created` | RFC3339 | 创建时间（排障） |

> 前三个是需求里点名的；其余是为了让「收养」能完整还原记录（M1 验收要求 reconcile 后库里能看到手工起的容器）。

---

## 7. 安全边界

### 7.1 不信任调用方（逐项复核）

| 入参 | 复核内容 | 失败码 |
| --- | --- | --- |
| `kind` | 枚举内 | `invalid_argument` |
| `base_image` | 白名单 + 与 kind 匹配 | `base_image_denied` |
| `memory_mb` | 32–2048 | `invalid_argument` |
| `cpu` | 0.05–4.00 | `invalid_argument` |
| `port` | 1024–65535 | `invalid_argument` |
| `ttl_seconds` | 0 或 60–604800 | `invalid_argument` |
| `slug` | 正则 + 全局唯一 | `conflict` |
| `name` | 长度 + 同 owner 唯一 | `conflict` |
| `owner`（头） | 必须是合法 uint64，且与 app.owner 一致 | `invalid_argument` / `app_not_found` |
| `revision` | 必须存在于该 app 的 builds | `invalid_argument` |
| 源码 tar | 路径、类型、体量、条目数 | `source_too_large` / `invalid_argument` |

**特权进程是最后一道防线**：即使 deeptalk 被攻破、传来越界参数，deepapps 也不会执行 `--privileged`、挂宿主目录、跑非白名单镜像。

### 7.2 tar 解包防护

| 攻击 | 防护 |
| --- | --- |
| 路径穿越 `../../etc/passwd` | 拒绝含 `..` 的路径；`filepath.Clean` 后再校验是否落在目标根内 |
| 绝对路径 `/etc/cron.d/x` | 拒绝以 `/` 或盘符开头的条目 |
| 符号链接出逃 | 丢弃 `TypeSymlink`；解包后**不跟随**任何链接 |
| 硬链接 | 丢弃 `TypeLink`（比校验目标更简单可靠） |
| 设备/管道/socket | 丢弃，只接受 `TypeReg` / `TypeDir` |
| tar 炸弹（膨胀） | 解包总量 ≤ 200MB、单文件 ≤ 40MB、条目 ≤ 5000 |
| 权限提升 | 只保留 `0755` / `0644`，其余归一 |
| 半途失败 | 先写 `.tmp-<ulid>/`，全部校验通过后原子 rename |

### 7.3 特权禁用清单（代码级）

`Privileged=false`、`NetworkMode` 只能是 `dt-u*`、`Binds` 必须为空、`Devices` 必须为空、`CapAdd` 必须为空、`CapDrop=["ALL"]`、`SecurityOpt` 含 `no-new-privileges`、`PidMode/IpcMode/UTSMode` 必须是默认值。**每一项都在创建容器前做断言**，违反则拒绝部署（`internal_error` + `ERROR` 日志），而不是"尽量改正"。

### 7.4 日志与脱敏

- 不打印 `X-Deepapps-Key`（访问日志里以 `***` 代替）。
- 不打印容器环境变量全文（可能含用户密钥），只打印 `PORT`。
- 源码内容不进日志；构建日志落盘但只保留尾部（`log_tail` 16KB、完整日志文件 1MB 上限）。
- 事件回调 body 不含公网 URL、不含源码内容。

---

## 8. 目录结构与分层

### 8.1 目录树

```text
deepapps/
├── cmd/
│   └── deepapps/
│       └── main.go                 # 入口：只 New/Add/Run/Waiting，不写路由不连库
├── bootstrap/                      # 组合根：装配 + 生命周期（启动顺序即依赖顺序）
│   ├── boost.go                    # Boost：Add/Run/Waiting，逆序关闭
│   ├── bootstrap.go                # Bootstrap 接口 Start/End，失败回滚已启动设备
│   ├── config.go                   # 配置加载：app.yaml → 环境变量覆盖 → 校验
│   ├── logging.go                  # slog 初始化（级别/格式/脱敏）
│   ├── database.go                 # SQLite 打开、Pragma、迁移、关闭
│   ├── engine.go                   # Docker 客户端：Ping、版本协商、关闭
│   ├── http.go                     # Gin 监听、路由装配、优雅关闭
│   ├── workers.go                  # 构建 worker pool 装配（全局2/单用户1）
│   ├── dispatcher.go               # 事件投递协程装配
│   └── scheduler.go                # reconcile / recycle 定时器装配
├── apis/                           # 控制器：只绑定、格式校验、编排、写响应
│   ├── router.go                   # 路由汇总（/v1 分组 + 中间件）
│   ├── middleware/
│   │   ├── auth.go                 # X-Deepapps-Key 定长比较 + Owner 解析
│   │   ├── recovery.go             # panic → internal_error，避免进程退出
│   │   ├── accesslog.go            # 访问日志（脱敏、耗时、request id）
│   │   └── requestid.go            # X-Request-Id 透传/生成
│   ├── requests/                   # 入参 DTO，自带宽 Bind(c) error
│   │   ├── app.go                  # 创建/列表/详情
│   │   ├── source.go               # 源码上传（流式，不走 Bind）
│   │   ├── build.go                # 构建触发/查询
│   │   ├── lifecycle.go            # start/stop/restart/rollback
│   │   └── log.go                  # 日志 tail
│   ├── responses/                  # 出参 DTO + 错误信封 + helper
│   │   ├── envelope.go             # ErrorEnvelope + Fail/FailCode + 状态映射
│   │   ├── app.go                  # AppResponse/AppDetailResponse/ContainerView
│   │   ├── build.go                # BuildResponse
│   │   ├── log.go                  # LogResponse
│   │   └── reconcile.go            # ReconcileResponse
│   └── v1/                         # 按版本分目录
│       ├── app.go                  # 创建/列表/详情/删除
│       ├── source.go               # 源码上传
│       ├── build.go                # 构建触发/查询
│       ├── lifecycle.go            # 启停/重启/回滚
│       ├── log.go                  # 容器日志
│       └── system.go               # reconcile / healthz
├── internal/
│   ├── config/
│   │   └── config.go               # 配置结构体（多包共享，禁止反向依赖 bootstrap）
│   ├── docker/                     # Engine API 封装：SDK 类型只在这里出现
│   │   ├── client.go               # 客户端构造/超时/Ping/版本协商
│   │   ├── container.go            # create/start/stop/remove/inspect/list
│   │   ├── image.go                # build/inspect/remove/tag
│   │   ├── network.go              # ensure/remove/attach
│   │   ├── volume.go               # ensure/remove
│   │   ├── stats.go                # CPU%/内存/网络字节 采样与计算
│   │   ├── logstream.go            # 日志多路解复用 + 尾部截断
│   │   ├── types.go                # 领域 DTO（ContainerSpec/ContainerView/...）
│   │   └── errors.go               # ErrNotFound/ErrConflict/ErrUnavailable 归一
│   ├── app/                        # 应用业务
│   │   ├── model.go                # App 结构体 + Migrate + 错误变量 + dal*
│   │   ├── service.go              # 创建/查询/删除/启停编排
│   │   ├── deploy.go               # 部署流水线（构建→起容器→健康→裁剪）
│   │   ├── source.go               # 源码落盘、revision 分配
│   │   ├── prune.go                # 保留集合计算与裁剪
│   │   ├── limits.go               # 白名单/限额校验/网络名/镜像名/容器名
│   │   ├── health.go               # 健康检查探测
│   │   └── lock.go                 # 每 app 键控锁（进程内串行）
│   ├── build/                      # 版本与构建
│   │   ├── model.go                # Build 结构体 + Migrate + dal*
│   │   ├── service.go              # 构建状态机、入队、结果查询
│   │   ├── worker.go               # worker pool（全局2/单用户1，队列64）
│   │   ├── dockerfile.go           # 各 kind 的 Dockerfile 模板 + 上下文打包
│   │   └── logbuf.go               # 构建日志累积（尾部保留 + 体积上限）
│   ├── event/                      # 事件 outbox 与投递
│   │   ├── model.go                # Event 结构体 + Migrate + dal*
│   │   ├── service.go              # Publish（事务内取 seq）
│   │   ├── dispatcher.go           # unix socket 投递 + 退避重试 + 重启续投
│   │   └── payload.go              # 事件类型常量 + detail 结构体 + 4KB 截断
│   ├── recycle/                    # TTL 与闲置回收
│   │   ├── policy.go               # 纯函数判定（TTL/闲置/应否回收）
│   │   └── service.go              # 扫描与执行回收
│   ├── reconcile/                  # 对齐
│   │   └── service.go              # 容器收养/修正/孤儿网络/中断收敛
│   └── model/
│       ├── ids.go                  # ULID 生成（小写）+ 前缀常量
│       └── clock.go                # 时间源（测试可注入）
├── pkg/                            # 与业务无关、可复用
│   ├── tarload/
│   │   ├── unpack.go               # 安全解包（上述防护）
│   │   └── validate.go             # 路径校验纯函数（便于单测）
│   └── unixhttp/
│       └── client.go               # unix socket HTTP 客户端（事件回调）
├── configs/
│   ├── app.yaml                    # 默认配置
│   └── app-prod.yaml               # 生产覆盖
├── migrations/
│   └── 0001_init.sql               # 建表（生产不用 AutoMigrate）
├── Makefile                        # build/test/vet/fmt/run/build-all
├── make.bat                        # Windows 等价
├── Dockerfile                      # 多阶段：编译 → alpine 运行
├── docker-compose.yml              # 挂 docker.sock、/run/dt、数据卷
├── .dockerignore
├── .gitignore
├── AGENTS.md                       # 唯一事实来源（M1 交付）
├── SPEC.md                         # 契约索引（指向本文件）
├── SPEC_v1.0.0.md                  # 本文件
└── go.mod / go.sum
```

### 8.2 依赖方向

```text
cmd → bootstrap → apis → internal/{app,build,event,recycle,reconcile,docker,config}
                                          ↓
                                   internal/model, pkg/*
```

- `apis` **不** import `bootstrap`；`internal` **不** import `apis`/`bootstrap`。
- `pkg/*` **不** import 任何业务包。
- 业务包之间：`app → build`（入队构建）、`app → event`（发事件）、`build → event`、`build → docker`、`app → docker`、`reconcile → app/build/docker`、`recycle → app/docker`。
- **`build` 不 import `app`**：构建完成后要执行「起容器」属于业务编排，用消费方接口注入：

```go
// internal/build/worker.go —— 接口定义在消费方（build），实现方是 app。
// OnBuilt 在构建成功后被调用，负责起容器、健康检查、裁剪。
type OnBuilt interface {
	DeployBuilt(ctx context.Context, appID string, revision uint32) error
}
```

`bootstrap` 里 `buildSvc.SetOnBuilt(appSvc)` 完成装配，**没有循环依赖**。

### 8.3 各包职责边界

| 包 | 做 | 不做 |
| --- | --- | --- |
| `apis/*` | 绑定、格式校验、调用 internal、写响应 | 业务判断、SQL、事务、起容器 |
| `internal/app` | 应用生命周期、部署编排、裁剪、限额 | 直接拼 Docker SDK 类型 |
| `internal/build` | revision 状态、队列、Dockerfile、构建日志 | 起容器（交给 `OnBuilt`） |
| `internal/docker` | Engine API 调用、超时、错误归一、DTO | 业务判断、读写 DB |
| `internal/event` | outbox、seq、投递、重试 | 决定事件内容（由业务传入） |
| `internal/reconcile` | 对齐与收养 | 部署、构建 |
| `internal/recycle` | TTL/闲置判定与回收 | 构建、回滚 |
| `pkg/tarload` | 安全解包 | 分配 revision、写 DB |

---

## 9. 依赖清单

> 已在本机实测：`CGO_ENABLED=0` 全量组合编译通过，二进制 27MB，模块图 116 个包（含间接）。

### 9.1 直接依赖

| 模块 | 版本 | 用途 | 为什么选它 |
| --- | --- | --- | --- |
| `github.com/gin-gonic/gin` | `v1.12.0` | HTTP 路由与中间件 | 与 deeptalk 同版本，团队约定 |
| `gorm.io/gorm` | `v1.31.2` | ORM | 与 deeptalk 一致 |
| `github.com/glebarez/sqlite` | `v1.11.0` | SQLite 驱动（**纯 Go**） | 保持 `CGO_ENABLED=0`，可直接交叉编译；deeptalk 同款 |
| `github.com/docker/docker` | `v28.5.2+incompatible` | Docker Engine API 客户端 | 官方 SDK：版本协商、日志解复用、错误类型都是现成的，不自己拼 multipart/JSON |
| `github.com/oklog/ulid/v2` | `v2.1.2` | ULID 生成 | 26 字符、可按时间排序、无依赖；等于事件 id 的既定形态 |
| `gopkg.in/yaml.v3` | `v3.0.1` | 配置解析 | 与 deeptalk 一致 |

标准库承担：`log/slog`（日志）、`net/http`（unix socket 客户端）、`archive/tar`（解包/打包）、`crypto/subtle`（定长比较）、`crypto/rand`（密钥、随机后缀）、`context`（取消与超时）、`sync`（worker pool、键控锁）。

### 9.2 关于 Docker SDK 的取舍（写清楚，免得后面反复）

- `github.com/docker/docker v28.5.2+incompatible` 是 **`+incompatible`** 模块（仓库该 tag 没有 go.mod），必须由我们的 `go.mod` 兜住它的间接依赖。实测 116 个模块、27MB 二进制，**可以接受**。
- 所有 SDK 类型**只允许出现在 `internal/docker` 内部**，对外暴露 `internal/docker/types.go` 的领域 DTO。理由：SDK 升级面收在一个包里；业务层不感知 API 版本差异。
- 备选方案（**不采用**，记录理由）：手写 Engine API 客户端（`net/http` + unix socket，约 400 行）。优点是零重依赖、超时完全可控；缺点是日志多路解复用、构建流事件解析、API 版本兼容都要自己维护。M1 若发现 SDK 在本机/目标机有阻塞性问题，再切到这个方案，只影响 `internal/docker`。

### 9.3 明确不引入

| 项 | 理由 |
| --- | --- |
| `logrus` / `zap` | `log/slog` 够用（deeptalk 同款），少一个依赖 |
| `viper` | 只需 yaml + 环境变量覆盖，`yaml.v3` + 20 行覆盖逻辑即可 |
| `golang.org/x/sync` | 只需要固定大小 worker pool 与并发限制，`sync.WaitGroup` + channel 足够 |
| Docker CLI 二进制 | 走 SDK，不 fork CLI（CLI 参数拼接更容易被注入） |
| 构建器 BuildKit 会话封装 | 我们只用 `ImageBuild`（daemon 端构建）：Dockerfile 由我们生成、无复杂特性，不需要 BuildKit 的 session 协议 |
| 任何 ORM 之外的数据层 | 按 deeptalk 约定：`model.go` + `dal*` 函数，不要 Repository |

### 9.4 工具链

| 项 | 版本 |
| --- | --- |
| Go | `go 1.26.0`（与 deeptalk 一致；本机 `~/.gvm/gos/go1.26.0`） |
| 模块代理 | `GOPROXY=https://goproxy.cn,direct`、`GOSUMDB=sum.golang.google.cn` |
| 编译缓存 | 仓库内 `.gocache/.gomodcache/.gopath`（已在 `.gitignore`），避免写 `$HOME` 被沙箱拦 |
| CGO | `CGO_ENABLED=0`（纯 Go SQLite） |

---

## 10. 配置项

`configs/app.yaml` → `configs/app-{env}.yaml` → 环境变量（`DEEPAPPS_*`，优先级最高）。必填项启动即校验，缺失直接退出。

```yaml
app:
  name: deepapps                 # 应用名，用于日志
  env: dev                       # dev / prod
  addr: 0.0.0.0:9823             # 命令面监听地址
  api_key: ""                    # 32 字节随机密钥；生产必须由 DEEPAPPS_API_KEY 覆盖
  timezone: Asia/Shanghai        # 出参时间时区
  data_dir: data                 # 数据根目录（源码/构建日志/SQLite 都在其下）
  log_level: info                # debug / info / warn / error

database:
  dsn: data/deepapps.db          # SQLite 文件；相对 data_dir

docker:
  host: unix:///var/run/docker.sock  # 唯一 socket 持有者
  api_timeout_seconds: 30        # 单次 API 调用超时（长操作单独放宽）
  negotiate_version: true        # 与 daemon 协商 API 版本

build:
  global_concurrency: 2          # 全局并行构建数
  per_owner_concurrency: 1       # 每用户并行构建数
  queue_size: 64                 # 队列上限，满则 quota_exceeded
  timeout_seconds: 600           # 单次构建超时
  source_max_bytes: 41943040     # 40MB，与 deeptalk 侧取小者
  unpack_max_bytes: 209715200    # 解包总量 200MB
  unpack_max_files: 5000         # 条目上限
  log_tail_bytes: 16384          # 构建日志落库上限
  log_file_max_bytes: 1048576    # 完整构建日志文件上限
  network: bridge                # bridge / none（none 只能跑无依赖的静态应用）
  goproxy: https://goproxy.cn,direct  # go 构建阶段的依赖代理

runtime:
  memory_mb_default: 128
  memory_mb_min: 32
  memory_mb_max: 2048
  cpu_default: 0.5
  cpu_min: 0.05
  cpu_max: 4.0
  port_default: 8080
  pids_limit: 128                # 固定，不可被调用方覆盖
  ttl_seconds_default: 3600
  ttl_seconds_max: 604800        # 7 天
  health_timeout_seconds: 60
  health_interval_ms: 500
  health_path: /
  stop_timeout_seconds: 10
  crash_loop_window_seconds: 600 # 崩溃循环判定窗口
  crash_loop_restarts: 5         # 窗口内重启次数阈值

recycle:
  enabled: true
  idle_seconds: 1800             # 闲置回收阈值；0 = 关闭
  scan_interval_seconds: 30

reconcile:
  enabled: true
  interval_seconds: 60
  adopt_unknown_containers: true

event:
  socket: /run/dt/internal.sock  # deeptalk 监听的 unix socket
  path: /internal/appd/events
  timeout_seconds: 5
  retry_delays: [1s, 5s, 30s, 2m, 5m]  # 5 次重试的退避
  queue_size: 256
  concurrency: 4                 # 不同 app 的并行投递数
  log_tail_bytes: 4096           # 事件 detail 里的日志上限

quota:
  apps_per_owner: 20
  total_apps: 200
```

**环境变量覆盖规则**：`DEEPAPPS_` + 大写路径，`.` → `_`，例 `DEEPAPPS_DOCKER_HOST`、`DEEPAPPS_BUILD_GLOBAL_CONCURRENCY`、`DEEPAPPS_API_KEY`。

---

## 11. 待确认事项

以下 4 点需求里没有写死，契约里已给默认值。**不回复即按默认实现**，M1 前改都不贵。

| # | 问题 | 契约默认 | 备选 |
| --- | --- | --- | --- |
| 1 | **闲置判定信号**：deepapps 不在数据链路上，看不到 HTTP 访问 | 用容器网卡累计字节增量近似（6.7），并接受「零流量即闲置」 | deeptalk 每次反代后调 `POST /v1/apps/:id/touch`（需新增接口，v1.1 再说） |
| 2 | **构建是否自动启动**：`POST /build` 是否包含起容器 | **是**，build 即「部署」；`start` 只用于停止后恢复 | build 只造镜像，起容器由调用方单独调 `start`（会多一个竞态窗口） |
| 3 | **回调「最多 5 次」的口径** | 1 次初始 + **5 次重试**（= 6 次尝试），对应给的 5 个退避 | 5 次总尝试（只用前 4 个退避，`5m` 用不上） |
| 4 | ~~`nginx:alpine` 在白名单里的角色~~ | **已定：不引入 nginx**。白名单只保留 alpine 族（+ debian 族预留），静态应用统一 busybox httpd | — |

另有两项实现期取舍，一并说明（不需要现在决定）：

- **部署失败不自动回滚**：新版本健康检查失败 → 应用进入 `failed`（旧容器已停），由调用方决定是否 `POST /rollback`。理由：自动回滚会让 `status` 与 `revision` 语义变得不可预测，且隐藏真实失败。
- **`ReadonlyRootfs`**：v1 关闭（部分运行时需要写根文件系统）。后续若各 kind 都能只读运行，再按 kind 开启。

---

## 12. 里程碑验收与单测矩阵

### 12.1 验收（与需求一致，只补可执行细节）

| 里程碑 | 验收动作 | 通过标准 |
| --- | --- | --- |
| **M1 只读** | 手工 `docker run` 一个带 `deeptalk.*` label 的容器 → `POST /v1/reconcile` → `GET /v1/apps` | 库里出现该应用，`container.state` 与真实一致 |
| **M2 构建启动** | 传一个只有 `index.html` 的目录 → `POST /build` → 等 `build.succeeded` | 镜像 `deepapps/<app>:r1` 存在，容器 `running`，`curl http://<容器IP>:8080/` 返回页面，deeptalk 收到 `app.started` |
| **M3 回收与保留** | 连续部署 5 次 → 检查源码目录与镜像；把 TTL 设 60s → 等 | 只剩 3 份源码 + 3 个镜像（运行中那个必在）；到点后容器消失且收到 `app.recycled` |
| **M4 回滚与统计** | `POST /rollback {revision:2}` → `GET /logs` → `GET /v1/apps/:id` | 秒级切回（不重建）；日志尾部可读；`stats.cpu_percent/memory_bytes` 有值 |

> **环境限制**：当前开发机**没有** Docker（无 CLI、无 `/var/run/docker.sock`）。所以 M1 的"手工 docker run + reconcile"无法在本机执行，需要：
> ① 部署机（有 Docker 的目标机）跑验收；或
> ② 本机安装 Docker 后自测。
> 在此之前，`internal/docker` 必须有**假引擎**（`fakeEngine`）支撑单测与本地流水线联调，保证不依赖真实 daemon 也能覆盖 80% 逻辑。**这是 M1 的第一件事**。

### 12.2 单测矩阵（需求点名的全覆盖）

| # | 测试对象 | 用例 | 边界 |
| --- | --- | --- | --- |
| 1 | `recycle/policy.go` | TTL 到期 / 未到期 / `ttl_seconds=0` 不过期 | `expires_at == now` 恰好相等；时钟回拨 |
| 2 | `recycle/policy.go` | 闲置到期 / 未到期 / 关闭闲置回收 | `last_access_at=nil`（从未访问）；流量增量为 0 |
| 3 | `app/prune.go` `RetainSet` | 最近 3 个 ∪ 运行中 | **运行中是最老版本时必须保留**；revision 少于 3 个；运行中在前 3 内（不重复计） |
| 4 | `event/dispatcher.go` | 1s/5s/30s/2m/5m 退避顺序、6 次后放弃 | 全部失败；第 3 次成功即停；`next_attempt_at` 落库可续投 |
| 5 | `event/service.go` | seq 单调、并发发布不重号 | 一起重启后续号；`UNIQUE(app_id,seq)` 冲突重试 |
| 6 | `build/dockerfile.go` | 白名单命中/拒绝（`FROM ubuntu`、`nginx:alpine`、kind 错配） | `base_image` 大小写、带 tag/不带 tag、与 kind 不匹配 |
| 7 | `app/limits.go` `NetworkName` | `42 → dt-u42`；`0` / 超大 uid | 负数、重复调用幂等 |
| 8 | `pkg/tarload` 路径校验 | `../`、绝对路径、符号链接、硬链接、设备文件全部丢弃 | 合法嵌套目录保留；路径长度边界；`filepath.Clean` 绕过尝试 |
| 9 | `build/dockerfile.go` | 4 个 kind 的 Dockerfile 生成 | static 缺 `index.html`；go 无 `go.sum` |
| 10 | `app/service.go` 状态机 | 非法迁移被拒（`running → build` 允许、`building → start` 拒绝） | 并发同 app 操作串行化 |
| 11 | `internal/docker` 假引擎 | 容器 CRUD/日志/stats 的封装行为 | daemon 返回 404/500 时的错误归一 |

### 12.3 不使用 `AutoMigrate` 作为生产路径

生产走 `migrations/0001_init.sql`；测试里用 `AutoMigrate` 或内存 SQLite。这条与 deeptalk 一致（它也是迁移优先）。

---

## 附录 A：一次完整部署的请求序列（供 deeptalk 对齐）

```text
1. POST   /v1/apps                       → 201 {id: app_01j...}
2. PUT    /v1/apps/app_01j.../source      → 200 {revision: 1, status: submitted}
3. POST   /v1/apps/app_01j.../build       → 202 {build_id: bld_01j..., revision: 1}
      ↳ 回调 build.started
      ↳ 回调 build.succeeded
      ↳ 回调 app.started (container.name, container.port)
4. GET    /v1/apps/app_01j...             → 200 {app, container:{ip, port, state}}
5. deeptalk 反代 /app/<slug>/ 到 container.ip:port
```

重新部署（第 2 次）：

```text
2'. PUT  .../source                       → 200 {revision: 2}
3'. POST .../build                        → 202
      ↳ 旧容器停止并删除 → 新容器创建 → 健康检查 → 回调 → 裁剪（保留 r2,r1）
```

回滚：

```text
POST /v1/apps/app_01j.../rollback {"revision": 1}
     → 200 {revision: 1, previous_revision: 2, rollback: true}
     ↳ 回调 app.started (detail.rollback = true)
     ↳ 裁剪：{running=r1} ∪ {r2,r1} = {r1,r2}
```

---

## 附录 B：常见错误码处置速查

| 场景 | 返回 | 调用方该做什么 |
| --- | --- | --- |
| 密钥配错 | `401 unauthorized` | 检查 `DEEPAPPS_API_KEY` |
| 传了 `FROM ubuntu` 类需求 | `400 base_image_denied` | 用 `kind` 默认镜像 |
| 源码 45MB | `413 source_too_large` | 让用户删产物后重传 |
| 构建中又点部署 | `202` + 同 `build_id` | 轮询 `GET .../builds/:bid` |
| 连续部署 5 次后回滚到 r1 | `410 image_gone` | 提示「该版本已清理，需重新构建」 |
| 容器被人工删掉后看日志 | `410 container_gone` | 先 `start` |
| 应用数超 20 | `429 quota_exceeded` | 先删不用的应用 |
| Docker 挂了 | `502 docker_unavailable` | 退避重试；daemon 恢复后 reconcile 自愈 |
