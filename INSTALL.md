# 部署手册

面向目标机（Linux + Docker）的一次性初始化与后续运维。**这是给人和 AI 都能照着做的操作手册。**

---

## 1. 前置条件

| 项 | 要求 |
| --- | --- |
| Docker | ≥ 24（需要 `docker compose` v2、`unless-stopped` 重启策略） |
| 权限 | deepapps 以 **非 root + docker 组** 运行，绝不 root |
| 端口 | `127.0.0.1:9823` 空闲（控制面只监听回环） |
| 目录 | `/srv/deepapps`（配置与数据）、`/srv/dt-run`（事件 socket） |

```bash
# 确认 docker 组 GID（后面要填进 .env）
stat -c '%g' /var/run/docker.sock      # 常见 996 / 998 / 999
docker compose version
```

---

## 2. 初始化目录

```bash
mkdir -p /srv/deepapps/{data,backups} /srv/dt-run
cp docker-compose.prod.yml /srv/deepapps/
cp scripts/deploy.sh /srv/deepapps/
chmod +x /srv/deepapps/deploy.sh

# 数据目录必须归容器内的 uid 10001 所有，否则启动后无法写 SQLite 与源码
chown -R 10001:10001 /srv/deepapps/data

# 事件 socket 目录：deeptalk(uid?) 与 deepapps(uid 10001) 都要能连接。
# 注意 1777 的末位是**执行位**——目录没有 x 就无法进入，可能连 stat 都报 Permission denied。
# 应用容器**不**挂载这个目录（否则任意应用都能伪造部署事件）。
chmod 1777 /srv/dt-run

# 校验：应有 drwxrwxrwt
ls -ld /srv/dt-run
```

---

## 3. 配置 `.env`

```bash
cd /srv/deepapps
cp .env.example .env
chmod 600 .env
```

必须改的三项：

| 变量 | 说明 |
| --- | --- |
| `DEEPAPPS_API_KEY` | 32 字节随机串：`openssl rand -hex 32`；deeptalk 侧必须配同一个 |
| `DOCKER_GID` | 上一步 `stat` 出来的 GID |
| `DEEPAPPS_DATA_DIR` | 默认 `/srv/deepapps/data` |

其余保持默认即可（全部配置项见 `configs/app.yaml` 注释）。

---

## 3.5 配置在哪里（重要）

与 deeptalk 一致：**配置写在 `configs/app.yaml` 与 `configs/app-prod.yaml`，随镜像发布**。
容器环境变量只承担三类职责：

| 类别 | 放在哪 | 例子 |
| --- | --- | --- |
| 应用配置 | `configs/app*.yaml` | 监听地址、数据目录、MCP 端口、并发、配额 |
| 密钥 | `.env` | `DEEPAPPS_API_KEY` |
| 宿主侧路径 | `.env` | `HOST_DATA_DIR`、`HOST_RUN_DIR`、`DOCKER_GID` |

**不要把配置项塞进 `.env`**：环境变量优先级高于 yaml，写进去会悄悄盖掉配置文件——
改 yaml 不生效、改环境变量才生效，这种问题排查起来极其费劲（而且宿主路径还会被
注入容器，把容器内的 `/app/data` 覆盖成宿主路径）。

加载顺序（`internal/config.Load`）：

```
内置默认 → configs/app.yaml → configs/app-{env}.yaml → 环境变量
```

`DEEPAPPS_ENV=prod` 决定加载 `app-prod.yaml`；容器内工作目录是 `/app`，
所以 `configs/` 与 `/app/configs` 都能找到，不需要额外设置配置目录。

改配置要重新发布（配置在镜像里）：`git tag vX && git push origin vX`。

## 4. 首次部署

镜像来自 `ghcr.io/xjqxz2/deepapps`。若目标机暂时拉不到 GHCR，
也可以在服务器上用 `docker-compose.yml`（带 `build:`）本地构建：

```bash
cd /srv/deepapps
# 方式 A：从 GHCR 拉（CI 推过镜像后）
./deploy.sh latest

# 方式 B：本地构建（首次或离线）
git clone git@github.com:xjqxz2/deepapps.git /tmp/deepapps-src
cd /tmp/deepapps-src && docker build -t ghcr.io/xjqxz2/deepapps:local .
cd /srv/deepapps
DEEPAPPS_IMAGE=ghcr.io/xjqxz2/deepapps DEEPAPPS_IMAGE_TAG=local ./deploy.sh local
```

部署成功标志：脚本最后打印 `部署成功`，且

```bash
curl -s localhost:9823/healthz
# {"status":"ok","docker":"ok","builds":0,"undelivered":0,"version":"..."}
docker logs --tail 30 deepapps
```

---

## 5. 与 deeptalk 对接

deepapps 用 `network_mode: host` 并把控制面绑在 `127.0.0.1:9823`。
deeptalk 是容器，默认**连不到宿主的回环地址**，需要给它加一条 host-gateway：

```yaml
# /srv/deeptalk/docker-compose.prod.yml 的 deeptalk 服务下
services:
  deeptalk:
    extra_hosts:
      - "host.docker.internal:host-gateway"
    environment:
      DEEPAPPS_BASE_URL: http://host.docker.internal:9823
      DEEPAPPS_API_KEY: ${DEEPAPPS_API_KEY}
```

事件回调方向相反：deeptalk 在共享目录里监听 `/run/dt/internal.sock`，把同一宿主目录
`/srv/dt-run` 挂进它自己的容器。**socket 必须让 uid 10001 能连接**——用 `chmod 0666`，
或建一个两边都在的组用 `0660`：

```bash
# deeptalk 启动后执行（或写进它的 entrypoint）
chmod 0666 /srv/dt-run/internal.sock
# 校验：容器内应能看到并连接
docker exec deepapps ls -l /run/dt/internal.sock
```


```yaml
    volumes:
      - /srv/dt-run:/run/dt
```

**注意**：应用容器**不要**挂载 `/srv/dt-run`——那等于把「伪造部署事件」的能力交给 AI 生成的代码。

反代应用流量时，deeptalk 有两种选择（都不需要它持有 docker.sock）：

1. 读 `GET /v1/apps/:id` 里的 `container.ip` + `port`，直接反代（最简单；IP 会随重启变化，需在收到
   `app.started` 时刷新）；
2. 让 deeptalk 加入 `dt-u<uid>` 网络用容器名解析（隔离性弱一些，但不用管 IP 变化）。

---

## 5.5 MCP 端点（给 deeptalk 用）

MCP 端点随主服务启动，默认监听 `127.0.0.1:9824`，**不需要额外部署**：

```bash
# 探活
curl -s http://127.0.0.1:9824/mcp/healthz     # {"status":"ok"}

# 确认监听（应只有回环）
ss -lntp | grep 9824
```

deeptalk 在容器里，连宿主要用 `host.docker.internal`：

```yaml
# deeptalk 的 compose
extra_hosts:
  - "host.docker.internal:host-gateway"
environment:
  DEEPAPPS_MCP_URL: http://host.docker.internal:9824/mcp
  DEEPAPPS_API_KEY: <与 /srv/deepapps/.env 里的一致>
```

> 不能写 `127.0.0.1:9824`——那是 deeptalk 自己容器内的回环。

配置项（`configs/app.yaml` 或环境变量）：

| 配置 | 环境变量 | 默认 |
| --- | --- | --- |
| `mcp.enabled` | `DEEPAPPS_MCP_ENABLED` | `true` |
| `mcp.listen` | `DEEPAPPS_MCP_LISTEN` | `127.0.0.1:9824` |

## 6. 自动发布（GitHub Actions）

流水线：`test` → `image`（构建并推 GHCR）→ `deploy`（SSH 到目标机跑 `deploy.sh`）。
镜像**不在 CI 里搬运**：目标机自己从 registry 拉（与 deepbbs 完全一致）。

### 6.1 照着 deepbbs 填就行

deepbbs 已经在这台机器上配好了同一套 secrets，**值可以直接照抄**——
同一台目标机、同一个部署用户、同一把密钥、同一份 known_hosts，只有路径不同。

`Settings → Secrets and variables → Actions`

**Secrets（5 项）**

| 名称 | 填什么 | 与 deepbbs 的差异 |
| --- | --- | --- |
| `DEPLOY_HOST` | `deeptalk.peon.top` | **相同** |
| `DEPLOY_USER` | `root` | **相同** |
| `DEPLOY_PORT` | `22` | **相同**（可留空，留空按 22） |
| `DEPLOY_SSH_KEY` | deepbbs 用的那把私钥，整个文件内容 | **相同**（同一台机器同一用户） |
| `DEPLOY_KNOWN_HOSTS` | deepbbs 用的那份 known_hosts | **相同** |

**Variables（2 项）**

| 名称 | 值 | 与 deepbbs 的差异 |
| --- | --- | --- |
| `DEPLOY_ENABLED` | `true` | **相同** |
| `DEPLOY_PATH` | `/srv/deepapps` | **不同**（deepbbs 是 `/srv/deepbbs`） |

> 只有 `DEPLOY_PATH` 必须改。其余照抄，因为部署目标是同一台机器。

### 6.2 如果找不到 deepbbs 那把密钥

密钥值在 GitHub 里读不回来（secret 只写不读），两个办法：

**A. 生成一把新的**（推荐，专用更安全）：

```bash
ssh-keygen -t ed25519 -f ~/.ssh/deepapps_ci_deploy -N '' -C 'deepapps-ci-deploy@github-actions'
ssh-copy-id -i ~/.ssh/deepapps_ci_deploy.pub root@deeptalk.peon.top
ssh-keyscan -p 22 -t ed25519,rsa deeptalk.peon.top > ~/.ssh/deepapps_ci_known_hosts

# 自测：能登录 + 能看到 deploy.sh（CI 里就是这么连的）
ssh -i ~/.ssh/deepapps_ci_deploy -o IdentitiesOnly=yes \
    -o UserKnownHostsFile=$HOME/.ssh/deepapps_ci_known_hosts -o StrictHostKeyChecking=yes \
    root@deeptalk.peon.top 'ls /srv/deepapps/deploy.sh'
```

然后 `DEPLOY_SSH_KEY` 填 `cat ~/.ssh/deepapps_ci_deploy` 的全部内容（含 BEGIN/END 两行），
`DEPLOY_KNOWN_HOSTS` 填 `cat ~/.ssh/deepapps_ci_known_hosts` 的全部内容。

**B. 用脚本一次配完**（需要 `gh auth login`）：

```bash
./scripts/setup-ci-secrets.sh
```

脚本会先验证密钥真能登录，再写入并回读确认。

### 6.3 目标机侧：镜像源

CI 不推镜像过来，所以目标机的 `.env` 要指向能拉到的 registry。
国内直连 ghcr.io 很慢，用镜像源（deepbbs 也是这么配的）：

```bash
# /srv/deepapps/.env
DEEPAPPS_IMAGE=ghcr.1ms.run/xjqxz2/deepapps
DEEPAPPS_IMAGE_TAG=v1.1.1
```

`deploy.sh` 会用 `docker compose pull` 拉目标 tag；拉不到但有本地镜像时回退使用本地镜像。
手工构建镜像时用 `SKIP_PULL=1 ./deploy.sh <tag>`。

### 6.4 发布

```bash
git tag v1.1.2 && git push origin v1.1.2
```

`deploy` job 只在「打 `v*` tag」时进入，是否真部署由 `DEPLOY_ENABLED` 决定
（开关在 job 内部判断，这样 Environment 层级配的变量也生效）。
也可手动触发：`Actions → docker → Run workflow`。

### 6.5 出问题先看这三处

| 现象 | 原因 |
| --- | --- |
| `Permission denied (publickey)` | `DEPLOY_SSH_KEY` 粘成了公钥，或公钥没进目标机 `authorized_keys` |
| `Host key verification failed` | `DEPLOY_KNOWN_HOSTS` 与目标机实际指纹不符（换机器/重装系统） |
| `拉取镜像失败且本机没有 …` | 目标机拉不到该 tag：确认 `.env` 的 `DEEPAPPS_IMAGE` 是镜像源，且 tag 已推送成功 |

## 7. 回滚

`deploy.sh` 会在健康检查失败时**自动**回到上一个 tag（`.env` 里的 `DEEPAPPS_IMAGE_TAG`）。

手动回滚：

```bash
cd /srv/deepapps
./deploy.sh <上一个 tag>
```

数据库回滚：`/srv/deepapps/backups/deepapps-<时间>.tar.gz`（每次部署前自动备份，保留 14 天）。
恢复时先停容器，解开覆盖 `data/`，再启动。

> **应用级回滚**是另一回事：`POST /v1/apps/:id/rollback {revision}`，用历史**镜像**秒级切回，
> 不重新构建；镜像已被保留策略裁掉时返回 `image_gone`，只能重传源码重建。

---

## 8. 排障

| 现象 | 排查 |
| --- | --- |
| `/healthz` 返回 503 | Docker 不可达。看容器是否加了 `group_add: docker GID`，socket 是否挂对 |
| 应用起不来，日志 `connect: permission denied` | 同上，或 `/srv/deepapps/data` 权限不对（应归 10001） |
| 健康检查一直超时 | 应用没有监听 `PORT` 指定的端口；或镜像的 CMD 不对 |
| 事件一直 `undelivered` 增长 | deeptalk 没监听 `/run/dt/internal.sock`，或目录权限不对 |
| `database is locked` | 只应出现在外部进程同时写库；deepapps 内部已单连接串行 |
| 磁盘涨 | 检查保留策略是否生效：`docker images | grep deepapps`、`du -sh /srv/deepapps/data/src` |

```bash
# 强制对齐一次（容器与库不一致时首选）
curl -s -X POST localhost:9823/v1/reconcile -H "X-Deepapps-Key: $KEY"

# 看某应用详情（容器 IP、状态、版本历史）
curl -s localhost:9823/v1/apps/<id> -H "X-Deepapps-Key: $KEY" -H 'X-Deepapps-Owner: 42'
```

---

## 9. 安全清单（上线前逐项确认）

- [ ] `.env` 权限 600，密钥不在仓库里
- [ ] 控制面只监听 `127.0.0.1:9823`（不对公网暴露）
- [ ] deepapps 容器**不是** root（`user: 10001:10001`）
- [ ] `/srv/dt-run` 没挂进任何应用容器
- [ ] 应用容器无宿主端口、无宿主目录挂载、无 `--privileged`
- [ ] 基础镜像只走白名单（alpine 族）
- [ ] 保留策略生效：`docker images | grep deepapps` 数量 ≤ revision 数
