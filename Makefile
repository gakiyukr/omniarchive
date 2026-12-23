# omniarchive 構建與測試。
# 目標環境：Linux 伺服器（CGO_ENABLED=0 純 Go 交叉編譯）；本機亦可用 build 直接編譯。
BINARY := omniarchive
GO := go
VERSION ?= 0.1.0-dev
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS := -s -w -X github.com/gakiyukr/omniarchive/internal/version.Version=$(VERSION) -X github.com/gakiyukr/omniarchive/internal/version.Commit=$(COMMIT)

.PHONY: web ensure-web build build-linux build-linux-amd64 build-linux-arm64 build-linux-all test vet fmt clean

web: ## 構建前端（npm ci + vite build）
	cd web && npm ci && npm run build

# 前端產物缺失時自動補構建，避免交付一個沒有 Web UI 的二進位。
ensure-web:
	@if [ ! -f web/dist/index.html ]; then echo "前端尚未構建，先執行 make web"; $(MAKE) web; fi

build: ensure-web ## 本機編譯到 bin/
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(BINARY) ./cmd/omniarchive

build-linux: build-linux-amd64 ## Linux amd64 交叉編譯（相容別名）

build-linux-amd64: ensure-web ## Linux amd64（x86_64）交叉編譯（純 Go，無 CGO）
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(BINARY)-linux-amd64 ./cmd/omniarchive

build-linux-arm64: ensure-web ## Linux arm64 交叉編譯（純 Go，無 CGO）
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(BINARY)-linux-arm64 ./cmd/omniarchive

build-linux-all: build-linux-amd64 build-linux-arm64 ## 同時編譯 Linux amd64 與 arm64

test: ## 執行全部單元測試
	$(GO) test ./...

vet: ## 靜態檢查
	$(GO) vet ./...

fmt: ## 格式化全部源碼
	$(GO) fmt ./...

clean: ## 清理構建產物（保留 .gitkeep 供 go:embed）
	rm -rf bin web/dist/assets web/dist/index.html
