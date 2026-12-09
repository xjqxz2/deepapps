#!/usr/bin/env bash
# 一条命令配好 GitHub Actions 的部署 secrets 与 variables。
#
# 用法：
#   ./scripts/setup-ci-secrets.sh [owner/repo]
#
# 前置：
#   1. 已安装并登录 GitHub CLI：gh auth login
#   2. 本机已有部署私钥与 known_hosts（默认路径见下，可用环境变量覆盖）
#
# 脚本只做三件事：校验输入 → 用 gh 写入 → 回读确认。
# 想手动在网页上填的话，看 INSTALL.md 第 6 节的对照表。
set -euo pipefail

REPO="${1:-xjqxz2/deepapps}"
KEY_PATH="${DEPLOY_SSH_KEY_FILE:-$HOME/.ssh/deepapps_ci_deploy}"
KNOWN_HOSTS_PATH="${DEPLOY_KNOWN_HOSTS_FILE:-$HOME/.ssh/deepapps_ci_known_hosts}"
HOST="${DEPLOY_HOST:-deeptalk.peon.top}"
USER_NAME="${DEPLOY_USER:-root}"
PORT="${DEPLOY_PORT:-22}"
PATH_ON_SERVER="${DEPLOY_PATH:-/srv/deepapps}"

die() { echo "错误：$*" >&2; exit 1; }

command -v gh >/dev/null 2>&1 || die "没装 GitHub CLI。装好后执行 gh auth login，或按 INSTALL.md 第 6 节手动填。"
gh auth status >/dev/null 2>&1 || die "gh 未登录。先执行：gh auth login"

[ -f "$KEY_PATH" ] || die "找不到部署私钥：$KEY_PATH
生成方式：
  ssh-keygen -t ed25519 -f ~/.ssh/deepapps_ci_deploy -N '' -C 'deepapps-ci-deploy@github-actions'
  ssh-copy-id -i ~/.ssh/deepapps_ci_deploy.pub $USER_NAME@$HOST"

[ -f "$KNOWN_HOSTS_PATH" ] || die "找不到 known_hosts：$KNOWN_HOSTS_PATH
生成方式：ssh-keyscan -p $PORT -t ed25519,rsa $HOST > $KNOWN_HOSTS_PATH"

# 私钥必须能登录，否则配了也是白配（这一步最容易出错，所以先验）
echo "== 校验部署密钥能否登录 $USER_NAME@$HOST =="
ssh -i "$KEY_PATH" -p "$PORT" -o IdentitiesOnly=yes \
    -o UserKnownHostsFile="$KNOWN_HOSTS_PATH" -o StrictHostKeyChecking=yes \
    -o BatchMode=yes -o ConnectTimeout=8 "$USER_NAME@$HOST" \
    "test -f '$PATH_ON_SERVER/deploy.sh'" \
  || die "用这把密钥登录后找不到 $PATH_ON_SERVER/deploy.sh，检查用户名/路径/公钥是否已加入 authorized_keys"
echo "   OK"

echo "== 写入 secrets =="
printf '%s' "$HOST"      | gh secret set DEPLOY_HOST      --repo "$REPO"
printf '%s' "$USER_NAME" | gh secret set DEPLOY_USER      --repo "$REPO"
printf '%s' "$PORT"      | gh secret set DEPLOY_PORT      --repo "$REPO"
gh secret set DEPLOY_SSH_KEY      --repo "$REPO" < "$KEY_PATH"
gh secret set DEPLOY_KNOWN_HOSTS  --repo "$REPO" < "$KNOWN_HOSTS_PATH"

echo "== 写入 variables =="
gh variable set DEPLOY_ENABLED --repo "$REPO" --body "true"
gh variable set DEPLOY_PATH    --repo "$REPO" --body "$PATH_ON_SERVER"

echo "== 回读确认 =="
gh secret list   --repo "$REPO" | sed 's/^/  secret: /'
gh variable list --repo "$REPO" | sed 's/^/  var:    /'

cat <<EOF

完成。之后这样发布：
  git tag v1.1.2 && git push origin v1.1.2

流水线会：测试 → 构建镜像并推 GHCR → SSH 到目标机执行 deploy.sh <tag>
目标机自己从 registry 拉镜像（.env 里的 DEEPAPPS_IMAGE 指向国内镜像源），
CI 不搬运镜像。健康检查失败会自动回滚到上一个 tag。

前提：目标机 /srv/deepapps/.env 里
  DEEPAPPS_IMAGE=ghcr.1ms.run/xjqxz2/deepapps
EOF
