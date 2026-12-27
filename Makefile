# 工具版本的唯一来源：CI 通过 `make -s ci-env >> "$GITHUB_ENV"` 读取，workflow 里不得再写死。
GOLANGCI_LINT_VERSION := v2.12.2
GOVULNCHECK_VERSION   := v1.6.0
GORELEASER_VERSION    := 2.17.1
COSIGN_VERSION        := v3.1.2
ACTIONLINT_VERSION    := v1.7.12
NPM_NODE_VERSION      := 24
REDOCLY_CLI_VERSION   := 2.90.0
APIDIFF_VERSION       := v0.0.0-20261210151726-b1bff2ab1152
OASDIFF_VERSION       := v1.43.0
QEMU_BINFMT_IMAGE     := docker.io/tonistiigi/binfmt:qemu-v10.0.4@sha256:8f58e6214f4cc9dc83ce8f5acad1ece508eb6b20e696a8c1e9f274481982c541
# 发版演练用的本地镜像仓库，用来跑通正式发版才有的推送与按 digest 验收。
REGISTRY_IMAGE        := docker.io/library/registry:3.0.0@sha256:6c5666b861f3505b116bb9aa9b25175e71210414bd010d92035ff64018f9457e

.DEFAULT_GOAL := help
.PHONY: help build test bench vet lint fmt fmt-check tidy-check vuln actionlint openapi-lint compat snapshot card check ci-env install-tools

## help: 列出可用目标
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/^## /  /'

## build: 构建到 bin/kizuna
build:
	go build -trimpath -o bin/kizuna ./cmd/kizuna

## test: 运行测试（含竞态检测与覆盖率）
test:
	go test -race -shuffle=on -count=1 -coverprofile=coverage.out ./...

## bench: 运行性能压测并输出吞吐与 p50/p99 延迟
bench:
	go test -run=^$$ -bench=^Benchmark -benchmem -count=1 ./internal/app

## vet: go vet
vet:
	go vet ./...

## lint: golangci-lint
lint:
	golangci-lint run

## fmt: 格式化代码
fmt:
	gofmt -w .

## fmt-check: 检查格式（不写回）
fmt-check:
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "以下文件未格式化:"; echo "$$out"; exit 1; fi

## tidy-check: 检查 go.mod / go.sum 是否整洁
tidy-check:
	go mod tidy -diff

## vuln: govulncheck 依赖漏洞扫描
vuln:
	govulncheck ./...

## actionlint: 检查 GitHub Actions workflow
actionlint:
	actionlint

## openapi-lint: 用 Redocly CLI 校验 OpenAPI 3.1 规范（需本机 Node/npx）
openapi-lint:
	npx --yes @redocly/cli@$(REDOCLY_CLI_VERSION) lint api/adapter/v1/openapi.yaml

## compat: 适配接口不兼容变化必须标出破坏性变更（BASE 默认 origin/main，需 apidiff 与 oasdiff）
BASE ?= origin/main
compat:
	.github/scripts/check-breaking.sh $(BASE)

## snapshot: 本地演练发版构建（不签名、不推送）
snapshot:
	goreleaser release --snapshot --clean --skip=docker,sign,publish

## card: 检查并构建网页组件，更新授权页面内嵌的那一份（需本机 Node 22）
card:
	cd packages/kizuna && npm ci --no-fund --no-audit && npm run typecheck && npm test && npm run build
	cp packages/kizuna/dist/index.js internal/app/manage/kizuna-card.js

## check: 提交前的完整本地检查
check: fmt-check tidy-check vet lint test

## ci-env: 打印工具版本为 KEY=VALUE，供 CI 写入 $GITHUB_ENV
ci-env:
	@echo "GOLANGCI_LINT_VERSION=$(GOLANGCI_LINT_VERSION)"
	@echo "GOVULNCHECK_VERSION=$(GOVULNCHECK_VERSION)"
	@echo "GORELEASER_VERSION=$(GORELEASER_VERSION)"
	@echo "COSIGN_VERSION=$(COSIGN_VERSION)"
	@echo "ACTIONLINT_VERSION=$(ACTIONLINT_VERSION)"
	@echo "NPM_NODE_VERSION=$(NPM_NODE_VERSION)"
	@echo "REDOCLY_CLI_VERSION=$(REDOCLY_CLI_VERSION)"
	@echo "APIDIFF_VERSION=$(APIDIFF_VERSION)"
	@echo "OASDIFF_VERSION=$(OASDIFF_VERSION)"
	@echo "QEMU_BINFMT_IMAGE=$(QEMU_BINFMT_IMAGE)"
	@echo "REGISTRY_IMAGE=$(REGISTRY_IMAGE)"

## install-tools: 安装上述固定版本的开发工具
install-tools:
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	go install github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION)
	go install golang.org/x/exp/cmd/apidiff@$(APIDIFF_VERSION)
	go install github.com/oasdiff/oasdiff@$(OASDIFF_VERSION)
