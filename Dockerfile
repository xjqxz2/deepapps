# syntax=docker/dockerfile:1.7
# deepapps 单镜像：多阶段编译 → Alpine 运行层。
# 运行层刻意保持最小：只需要 ca-certificates（https 回调/拉镜像）、tzdata（时区）、wget（健康检查）。

ARG GO_VERSION=1.26

# ---------- 编译阶段 ----------
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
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
RUN --mount=type=cache,target=/go/pkg/mod \
    GOPROXY=${GOPROXY} go mod download

COPY . ./
RUN --mount=type=cache,target=/root/.cache/go-build \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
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

# 非 root 运行：容器本身也不该有 root 权限，真正的特权边界在 docker.sock 的组权限上。
USER deepapps

ENV TZ=Asia/Shanghai \
    DEEPAPPS_CONFIG_DIR=/app/configs \
    DEEPAPPS_DATA_DIR=/app/data \
    DEEPAPPS_ADDR=127.0.0.1:9823

VOLUME ["/app/data"]
EXPOSE 9823

# 健康检查打 /healthz：Docker 不可达时它会返回 503，部署脚本据此回滚。
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
    CMD wget -qO- http://127.0.0.1:9823/healthz >/dev/null || exit 1

ENTRYPOINT ["/app/deepapps"]
