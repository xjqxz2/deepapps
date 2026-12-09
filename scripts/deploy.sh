#!/usr/bin/env bash
# 服务器端部署脚本：由 GitHub Actions 通过 SSH 调用，也可手动执行。
#
# 用法：./deploy.sh <image-tag>
#
# 设计要点（与 deeptalk 的部署脚本保持同一套习惯）：
#   1. 部署前备份 SQLite（db + wal + shm 必须一起备份，否则快照不一致）；
#   2. 默认从 registry 拉取镜像（可用 .env 里的 DEEPAPPS_IMAGE 指向国内镜像源），
#      拉不到时回退到本机已有镜像；SKIP_PULL=1 可强制只用本地镜像；
#   3. 健康检查失败自动回滚到上一个 tag；
#   4. 只清理本项目仓库的旧镜像，且保留最近 KEEP_IMAGES 个。
set -euo pipefail

TAG="${1:?usage: deploy.sh <image-tag>}"
if [[ ! "$TAG" =~ ^[A-Za-z0-9._-]+$ ]]; then
  echo "非法镜像 tag: $TAG" >&2
  exit 2
fi

APP_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$APP_DIR"

COMPOSE_FILE="${COMPOSE_FILE:-docker-compose.prod.yml}"
ENV_FILE=".env"

[ -f "$COMPOSE_FILE" ] || { echo "缺少 $APP_DIR/$COMPOSE_FILE" >&2; exit 1; }
[ -f "$ENV_FILE" ] || { echo "缺少 $APP_DIR/.env" >&2; exit 1; }

# 从 .env 读配置（不 source：.env 里可能有空格或特殊字符）
env_get() { grep -E "^$1=" "$ENV_FILE" 2>/dev/null | tail -1 | cut -d= -f2- || true; }

# 宿主侧数据目录：只用于备份，与容器内的 app.data_dir 是两回事
# （容器内固定 /app/data，由 app-prod.yaml 指定）。
DATA_DIR="${HOST_DATA_DIR:-$(env_get HOST_DATA_DIR)}"
DATA_DIR="${DATA_DIR:-$(env_get DEEPAPPS_DATA_DIR)}" # 兼容旧 .env
DATA_DIR="${DATA_DIR:-$APP_DIR/data}"
PORT="${DEEPAPPS_PORT:-$(env_get DEEPAPPS_PORT)}"
PORT="${PORT:-9823}"
IMAGE_REPO="${DEEPAPPS_IMAGE:-$(env_get DEEPAPPS_IMAGE)}"
IMAGE_REPO="${IMAGE_REPO%:*}"
PREV_TAG="$(env_get DEEPAPPS_IMAGE_TAG)"

echo "当前 tag: ${PREV_TAG:-none}；目标 tag: $TAG"

# ---------- 1) 备份数据库 ----------
# 源码目录不备份：它可以从 revision 重传，体积也可能很大；
# 真正不可再生的是 apps/builds/events 三张表。
if [ -f "$DATA_DIR/deepapps.db" ]; then
  mkdir -p "$APP_DIR/backups"
  BACKUP="$APP_DIR/backups/deepapps-$(date +%Y%m%d-%H%M%S).tar.gz"
  echo "停止容器以备份数据库..."
  docker compose -f "$COMPOSE_FILE" stop >/dev/null 2>&1 || true
  tar -czf "$BACKUP" -C "$DATA_DIR" deepapps.db deepapps.db-wal deepapps.db-shm 2>/dev/null \
    || tar -czf "$BACKUP" -C "$DATA_DIR" deepapps.db 2>/dev/null || true
  docker compose -f "$COMPOSE_FILE" start >/dev/null 2>&1 || true
  echo "已备份: $BACKUP"
  # 只保留最近 14 天的备份
  find "$APP_DIR/backups" -name 'deepapps-*.tar.gz' -mtime +14 -delete 2>/dev/null || true
fi

# ---------- 2) 拉取镜像 ----------
# 与 deepbbs 一致：默认走 registry 拉取（.env 里可配国内镜像源 ghcr.1ms.run），
# 拉不到时回退到本机已有镜像——CI 与手工部署都能用同一条路径。
if [ "${SKIP_PULL:-0}" = "1" ]; then
  echo "SKIP_PULL=1，跳过拉取（使用本机镜像 ${IMAGE_REPO}:${TAG}）"
else
  echo "拉取镜像 ${IMAGE_REPO}:${TAG} ..."
  # 镜像源会抽风：重试 5 次、每次间隔 5 秒（与 deepbbs 一致）。
  pull_ok=0
  for attempt in 1 2 3 4 5; do
    if DEEPAPPS_IMAGE_TAG="$TAG" docker compose -f "$COMPOSE_FILE" pull; then
      pull_ok=1
      break
    fi
    echo "镜像拉取失败（第 ${attempt}/5 次），5 秒后重试..." >&2
    sleep 5
  done
  if [ "$pull_ok" -ne 1 ]; then
    # 与 deepbbs 的唯一区别：本机已有该 tag 时允许回退（手工构建镜像的场景）。
    if docker image inspect "${IMAGE_REPO}:${TAG}" >/dev/null 2>&1; then
      echo "拉取失败，但本机已有 ${IMAGE_REPO}:${TAG}，继续使用本地镜像" >&2
    else
      echo "拉取失败且本机没有 ${IMAGE_REPO}:${TAG}，终止部署" >&2
      exit 1
    fi
  fi
fi

# ---------- 3) 启动 ----------
echo "启动新版本..."
DEEPAPPS_IMAGE_TAG="$TAG" docker compose -f "$COMPOSE_FILE" up -d --remove-orphans

# ---------- 4) 健康检查 ----------
echo "等待健康检查（127.0.0.1:${PORT}/healthz）..."
ok=0
for _ in $(seq 1 30); do
  if curl -fsS "http://127.0.0.1:${PORT}/healthz" >/dev/null 2>&1; then
    ok=1
    break
  fi
  sleep 2
done

if [ "$ok" -ne 1 ]; then
  echo "健康检查失败，尝试回滚..." >&2
  docker compose -f "$COMPOSE_FILE" logs --tail 50 deepapps >&2 || true
  if [ -n "${PREV_TAG:-}" ] && [ "$PREV_TAG" != "$TAG" ]; then
    DEEPAPPS_IMAGE_TAG="$PREV_TAG" docker compose -f "$COMPOSE_FILE" up -d --remove-orphans || true
  fi
  exit 1
fi

# 健康后才写入新 tag，下一次回滚才有目标
if grep -qE '^DEEPAPPS_IMAGE_TAG=' "$ENV_FILE"; then
  sed -i "s/^DEEPAPPS_IMAGE_TAG=.*/DEEPAPPS_IMAGE_TAG=${TAG}/" "$ENV_FILE"
else
  printf '\nDEEPAPPS_IMAGE_TAG=%s\n' "$TAG" >> "$ENV_FILE"
fi

# ---------- 5) 清理旧镜像 ----------
# 只删本项目仓库的镜像，保留最新 KEEP_IMAGES 个；容器正在用的镜像永不删除。
prune_images() {
  local keep="${KEEP_IMAGES:-3}"
  if [ -z "${IMAGE_REPO:-}" ]; then
    echo "未识别镜像仓库名，跳过旧镜像清理"
    return 0
  fi

  local removed=0 kept=0 index=0 id
  while read -r id; do
    [ -n "$id" ] || continue
    index=$((index + 1))
    if [ "$index" -le "$keep" ]; then
      kept=$((kept + 1))
      continue
    fi
    if docker ps -a --filter "ancestor=$id" --format '{{.ID}}' | grep -q .; then
      continue
    fi
    if docker rmi "$id" >/dev/null 2>&1; then
      removed=$((removed + 1))
    fi
  done < <(
    docker images --filter "reference=${IMAGE_REPO}*" --format '{{.ID}} {{.CreatedAt}}' \
      | sort -k2,3 -r \
      | awk '{print $1}' \
      | awk '!seen[$0]++'
  )
  echo "旧镜像清理：删除 ${removed} 个，保留 ${kept} 个（KEEP_IMAGES=${keep}）"
}

echo "部署成功: $TAG"
docker compose -f "$COMPOSE_FILE" ps
prune_images
