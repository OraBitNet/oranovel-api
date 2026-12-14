.PHONY: all build run test test-integration lint fmt fmt-check vet verify verify-deploy image release clean

VERSION ?= dev
BIN     := bin/oranovel$(if $(filter windows,$(shell go env GOOS)),.exe,)

# ---------------- Docker 端点探测（Windows） ----------------
# Docker Desktop 在 Windows 上把引擎放在命名管道里，DOCKER_HOST 通常是空的。
# testcontainers 的自动探测会逐条策略失败，最后把
# 「rootless Docker is not supported on Windows」一起抛出来——看起来像平台
# 不支持，实际只是没找到端点。结果就是所有基于容器的用例静默跳过。
#
# 端点按当前 docker context 反查，不硬编码 dockerDesktopLinuxEngine：
# 用 default context（docker_engine 管道）或直装 Docker Engine 的机器
# 硬编码会直接连不上。外部已设置 DOCKER_HOST 时尊重原值。
ifeq ($(OS),Windows_NT)
  ifeq ($(origin DOCKER_HOST),undefined)
    DOCKER_HOST := $(shell docker context inspect --format '{{.Endpoints.docker.Host}}' 2>/dev/null)
    ifeq ($(DOCKER_HOST),)
      DOCKER_HOST := npipe:////./pipe/docker_engine
    endif
  endif
  export DOCKER_HOST
endif

all: build

## 构建二进制
build:
	go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN) ./cmd/oranovel

## 本地运行（需 .env 中的 DB/Redis）
run: build
	$(BIN) serve

## 单元测试
test:
	go test ./... -race -count=1

## 集成测试（testcontainers 自动起 PostgreSQL）
test-integration:
	go test -tags=integration ./internal/... -count=1 -timeout 900s

## 格式化（写入）。范围与 CI 的 `gofmt -l .` 一致，否则本地修好了 CI 仍会红。
fmt:
	gofmt -w .

## 只检查不修改：CI 里跑的就是这一判定，本地用同一份避免两套标准
fmt-check:
	@out=$$(gofmt -l .); \
	if [ -n "$$out" ]; then \
		echo "Unformatted files (run 'make fmt' locally):"; \
		echo "$$out"; \
		exit 1; \
	fi

vet:
	go vet ./...
	go vet -tags=integration ./...

lint:
	golangci-lint run

## 发布前完整检查（含 compose 语法与镜像可构建性）
##
## 用 fmt-check 而不是 fmt：verify 是「检查」语义，自动改文件会让未格式化的
## 提交静默通过，CI 那边仍会失败。
verify: fmt-check lint vet test verify-deploy

## 只校验部署编排，不跑测试：CI 里与镜像构建并行
verify-deploy:
	docker compose -f deploy/docker-compose.yml config >/dev/null

## 构建生产镜像（不推送）
image:
	docker build -f deploy/Dockerfile --build-arg VERSION=$(VERSION) -t oranovel-api:$(VERSION) .

## 交付发行包（dist/oranovel-<版本>-<平台>/ + tar.gz）
VERSION ?= v1.0.0
release:
	go run ./tools/release -version $(VERSION)

## 本地更新检查联调用的模拟 Gitea 服务
mock-gitea:
	python tools/mock-gitea.py 9099

## 发布发行包到 Gitea Release（需 GITEA_TOKEN）
publish: release
	python tools/publish-gitea.py --version $(VERSION) \
		--files "$$(ls -t dist/oranovel-*-linux-amd64.tar.gz | head -1)" \
		        "$$(ls -t dist/oranovel-*-linux-amd64.tar.gz.sha256 | head -1)"

clean:
	rm -rf bin dist
