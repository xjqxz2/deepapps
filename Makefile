# deepapps 构建脚本
# 默认 CGO_ENABLED=0（纯 Go SQLite 驱动），可直接交叉编译。
APP        ?= deepapps
BIN_DIR    ?= bin
VERSION    ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo v1.0.0)
COMMIT     ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_TIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

CGO     ?= 0
GOFLAGS := -trimpath
LDFLAGS := -s -w \
  -X main.version=$(VERSION) \
  -X main.commit=$(COMMIT) \
  -X main.buildTime=$(BUILD_TIME)

# 依赖走中国镜像；缓存放在仓库内，避免沙箱/CI 写 $HOME 失败
GOPROXY    ?= https://goproxy.cn,direct
GOSUMDB    ?= sum.golang.google.cn
GOCACHE    ?= $(CURDIR)/.gocache
GOMODCACHE ?= $(CURDIR)/.gomodcache
export GOPROXY GOSUMDB GOCACHE GOMODCACHE

.PHONY: all build run test vet fmt tidy clean build-all build-linux build-linux-arm64 build-windows build-darwin smoke

all: build

build:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=$(CGO) go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/$(APP) ./cmd/deepapps

build-linux:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=$(CGO) GOOS=linux GOARCH=amd64 go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/$(APP)-linux-amd64 ./cmd/deepapps

build-linux-arm64:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=$(CGO) GOOS=linux GOARCH=arm64 go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/$(APP)-linux-arm64 ./cmd/deepapps

build-windows:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=$(CGO) GOOS=windows GOARCH=amd64 go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/$(APP)-windows-amd64.exe ./cmd/deepapps

build-darwin:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=$(CGO) GOOS=darwin GOARCH=arm64 go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o $(BIN_DIR)/$(APP)-darwin-arm64 ./cmd/deepapps

build-all: build-linux build-linux-arm64 build-windows build-darwin

run:
	go run ./cmd/deepapps

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w ./cmd ./apis ./bootstrap ./internal ./pkg ./migrations

tidy:
	go mod tidy

# 本地冒烟：起进程 → 健康检查 → 建应用 → 上传源码 → 查详情
smoke:
	@bash scripts/smoke.sh

clean:
	rm -rf $(BIN_DIR)
