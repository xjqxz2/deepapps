#!/usr/bin/env bash
# 本地冒烟脚本：不需要 Docker daemon，验证「HTTP + 鉴权 + 建应用 + 上传源码 + 状态机」。
#
# 用法：make smoke  （或 bash scripts/smoke.sh）
#
# 它跑在一个临时目录与随机端口上，不会碰你本地的 data/。
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

# 找到 go：CI 有 PATH；本机常见是 gvm 安装，需要手动补 PATH。
if ! command -v go >/dev/null 2>&1; then
  for candidate in "$HOME/.gvm/gos/go1.26.0/bin" "$HOME/.gvm/gos/go1.25.0/bin" /usr/local/go/bin /usr/lib/go/bin; do
    if [ -x "$candidate/go" ]; then
      PATH="$candidate:$PATH"
      export PATH
      break
    fi
  done
fi
command -v go >/dev/null 2>&1 || { echo "找不到 go，请先安装 Go 1.26 或把它加入 PATH"; exit 1; }

BIN=bin/deepapps
PORT="${SMOKE_PORT:-19823}"
KEY="smoke-key-1234567890abcdef"
TMP="$(mktemp -d)"
PID=""

cleanup() {
  if [ -n "$PID" ] && kill -0 "$PID" 2>/dev/null; then kill "$PID" 2>/dev/null || true; fi
  rm -rf "$TMP"
}
trap cleanup EXIT

echo "== 编译 =="
mkdir -p bin
CGO_ENABLED=0 go build -trimpath -o "$BIN" ./cmd/deepapps

echo "== 启动（临时目录 $TMP，端口 $PORT）=="
DEEPAPPS_API_KEY="$KEY" \
DEEPAPPS_ADDR="127.0.0.1:$PORT" \
DEEPAPPS_DATA_DIR="$TMP" \
DEEPAPPS_DOCKER_HOST="unix://$TMP/none.sock" \
DEEPAPPS_RECONCILE_ENABLED=false \
DEEPAPPS_RECYCLE_ENABLED=false \
"$BIN" >"$TMP/app.log" 2>&1 &
PID=$!

for _ in $(seq 1 30); do
  if curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1; then break; fi
  sleep 0.2
done

H=(-H "X-Deepapps-Key: $KEY" -H "X-Deepapps-Owner: 42")
BASE="http://127.0.0.1:$PORT"

echo "== 1. 鉴权：错误密钥必须 401 =="
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BASE/v1/apps" -H 'Content-Type: application/json' -d '{}')
[ "$code" = "401" ] || { echo "期望 401，实际 $code"; exit 1; }

echo "== 2. 建应用 =="
APP=$(curl -s -X POST "$BASE/v1/apps" "${H[@]}" -H 'Content-Type: application/json' \
  -d '{"name":"smoke-static","kind":"static","ttl_seconds":600}')
ID=$(printf '%s' "$APP" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
[ -n "$ID" ] || { echo "建应用失败: $APP"; exit 1; }
echo "   app_id=$ID"

echo "== 3. 上传源码 =="
mkdir -p "$TMP/src"
printf '<!doctype html><title>smoke</title><h1>ok</h1>\n' > "$TMP/src/index.html"
tar -C "$TMP/src" -cf "$TMP/src.tar" .
curl -fsS -X PUT "$BASE/v1/apps/$ID/source" "${H[@]}" --data-binary @"$TMP/src.tar" >/dev/null

echo "== 4. 路径穿越必须被拒 =="
# 用 GNU tar 的 --transform 造一个含 ../ 的条目（避免依赖 python）
printf 'evil\n' > "$TMP/victim.txt"
tar -C "$TMP" --transform 's,^,../,' -cf "$TMP/evil.tar" victim.txt 2>/dev/null \
  || tar -C "$TMP" -P -cf "$TMP/evil.tar" ../victim.txt
code=$(curl -s -o /dev/null -w '%{http_code}' -X PUT "$BASE/v1/apps/$ID/source" "${H[@]}" \
  --data-binary @"$TMP/evil.tar")
[ "$code" = "400" ] || { echo "路径穿越应返回 400，实际 $code"; exit 1; }

echo "== 5. 触发构建（无 Docker 时代码应优雅失败，而不是 500 崩溃）=="
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$BASE/v1/apps/$ID/build" "${H[@]}" \
  -H 'Content-Type: application/json' -d '{}')
[ "$code" = "202" ] || { echo "触发构建应返回 202，实际 $code"; exit 1; }
sleep 1

echo "== 6. 详情与分页列表 =="
curl -fsS "$BASE/v1/apps/$ID" "${H[@]}" >/dev/null
curl -fsS "$BASE/v1/apps?owner=42" "${H[@]}" >/dev/null

echo "== 7. 越权访问必须 404 =="
code=$(curl -s -o /dev/null -w '%{http_code}' "$BASE/v1/apps/$ID" \
  -H "X-Deepapps-Key: $KEY" -H "X-Deepapps-Owner: 43")
[ "$code" = "404" ] || { echo "越权应返回 404，实际 $code"; exit 1; }

echo "== 8. 删除应用 =="
# 有 Docker 时应 200；本脚本故意不依赖 daemon，因此 502（docker_unavailable）
# 也是契约内的合法结果——此时库里保留记录，由调用方重试，不会出现半删状态。
code=$(curl -s -o /dev/null -w '%{http_code}' -X DELETE "$BASE/v1/apps/$ID" "${H[@]}")
case "$code" in
  200) echo "   删除成功（200）" ;;
  502) echo "   daemon 不可用，按契约返回 502 并可重试（符合预期）" ;;
  *)   echo "删除接口返回了未预期的状态码: $code"; exit 1 ;;
esac

echo
echo "冒烟通过 ✅（日志: $TMP/app.log）"
