# deepapps 单镜像：多阶段编译 → Alpine 运行层。
# 运行层刻意保持最小：只需要 ca-certificates（https）、tzdata（时区）、wget（健康检查）。
#
# 兼容性说明：这里刻意**不使用** BuildKit 专有语法（`--mount=type=cache`、`FROM --platform=$BUILDPLATFORM`），
# 因为目标机可能没有 buildx 插件，只有 legacy builder。层缓存交给 CI 的
# docker/build-push-action 的 cache-from/cache-to 处理，效果等效。

ARG GO_VERSION=1.26

# ---------- 编译阶段 ----------
FROM golang:${GO_VERSION}-alpine AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown
# 构建期模块代理：国内环境默认走 goproxy.cn
ARG GOPROXY=https://goproxy.cn,direct

ENV CGO_ENABLED=0
WORKDIR /src

# 先只拷依赖清单，最大化利用层缓存
COPY go.mod go.sum ./
RUN GOPROXY=${GOPROXY} go mod download

COPY . ./
RUN GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildTime=${BUILD_TIME}" \
    -o /out/deepapps ./cmd/deepapps

# ---------- 运行阶段 ----------
FROM alpine:3.20

LABEL org.opencontainers.image.title="deepapps" \
      org.opencontainers.image.description="AI 应用的容器管理器（deeptalk 的运行时后端）"

RUN apk add --no-cache ca-certificates tzdata wget \
    && addgroup -S -g 10001 deepapps \
    && adduser -S -D -H -u 10001 -G deepapps deepapps \
    && mkdir -p /app/data /run/dt \
    && chown -R deepapps:deepapps /app

WORKDIR /app
COPY --from=build /out/deepapps /app/deepapps
COPY configs/ /app/configs/

# 兜底：COPY 会保留源文件的权限位。历史上踩过「本地文件是 600，镜像里非 root 用户读不了配置」
# 的坑，所以这里强制归一属主与「可读可进入」权限（X 只给目录加执行位）。
RUN chown -R deepapps:deepapps /app/configs && chmod -R a+rX /app/configs

# 非 root 运行：容器本身也不该有 root 权限，真正的特权边界在 docker.sock 的组权限上。
USER deepapps

# 这里**只**留时区。监听地址、数据目录、MCP 端口等一律由 configs/app-prod.yaml 决定：
# 镜像里写死 ENV 会盖掉 yaml（环境变量优先级最高），改配置就必须改镜像，非常难受。
# 工作目录是 /app，所以默认的 configs/ 正好是 /app/configs，不需要 CONFIG_DIR。
ENV TZ=Asia/Shanghai

VOLUME ["/app/data"]
# 仅作文档用途：9823 命令面、9824 MCP 端点（实际监听地址看 app-prod.yaml）
EXPOSE 9823 9824

# 健康检查打 /healthz：Docker 不可达时它会返回 503，部署脚本据此回滚。
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
    CMD wget -qO- http://127.0.0.1:9823/healthz >/dev/null || exit 1

ENTRYPOINT ["/app/deepapps"]
