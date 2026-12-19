SHELL := /bin/bash

PNPM ?= pnpm
VITE ?= $(PNPM) --filter @frostagent/web exec vite
ESLINT ?= $(PNPM) exec eslint
BUF ?= buf
GO ?= go
GOEXE := $(shell $(GO) env GOEXE 2>/dev/null)
BUILD_COMMIT := $(shell git rev-parse --verify HEAD 2>/dev/null)
BUILD_LDFLAGS := -X github.com/GuaiZai233/FrostAgent/internal/buildinfo.Commit=$(BUILD_COMMIT)
TOOLS_BIN := $(CURDIR)/.tools/bin
BUF_BIN := $(TOOLS_BIN)/buf$(GOEXE)
PROTOC_GEN_GO := $(TOOLS_BIN)/protoc-gen-go$(GOEXE)
PROTOC_GEN_CONNECT_GO := $(TOOLS_BIN)/protoc-gen-connect-go$(GOEXE)

export PATH := $(TOOLS_BIN):$(CURDIR)/node_modules/.bin:$(PATH)

.DEFAULT_GOAL := build

.PHONY: build build-api build-frostctl build-web build-web-dev check-web
.PHONY: dev serve-api serve-web
.PHONY: proto-generate proto-generate-go proto-generate-web proto-tools
.PHONY: lint test test-api test-web vet clean ci

build: build-api

build-api: build-web proto-generate-go
	mkdir -p ./bin
	$(GO) build -ldflags="$(BUILD_LDFLAGS)" -o ./bin/app$(GOEXE) ./cmd/app
	$(GO) build -ldflags="$(BUILD_LDFLAGS)" -o ./bin/frostctl$(GOEXE) ./cmd/frostctl

check-web: node_modules proto-generate-web
	$(PNPM) --filter @frostagent/web run check

build-web: node_modules proto-generate-web
	$(PNPM) --filter @frostagent/web run build

build-web-dev: node_modules proto-generate-web
	$(VITE) build --mode development

dev: proto-generate-go build-web-dev
	@set -euo pipefail; \
	$(GO) run -ldflags="$(BUILD_LDFLAGS)" ./cmd/app & api_pid=$$!; \
	$(VITE) & web_pid=$$!; \
	trap 'kill $$api_pid $$web_pid 2>/dev/null || true' INT TERM EXIT; \
	wait -n $$api_pid $$web_pid; \
	status=$$?; \
	kill $$api_pid $$web_pid 2>/dev/null || true; \
	exit $$status

serve-api: build-web proto-generate-go
	$(GO) run -ldflags="$(BUILD_LDFLAGS)" ./cmd/app

serve-web: node_modules proto-generate-web
	$(VITE)

proto-generate: proto-generate-go proto-generate-web

proto-tools: $(PROTOC_GEN_GO) $(PROTOC_GEN_CONNECT_GO) $(BUF_BIN)

$(BUF_BIN):
	mkdir -p $(TOOLS_BIN)
	GOBIN=$(TOOLS_BIN) $(GO) install github.com/bufbuild/buf/cmd/buf@v1.75.0

$(PROTOC_GEN_GO):
	mkdir -p $(TOOLS_BIN)
	GOBIN=$(TOOLS_BIN) $(GO) install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.11

$(PROTOC_GEN_CONNECT_GO):
	mkdir -p $(TOOLS_BIN)
	GOBIN=$(TOOLS_BIN) $(GO) install connectrpc.com/connect/cmd/protoc-gen-connect-go@v1.20.0

proto-generate-go: proto-tools
	$(BUF) generate --template buf.gen.yaml

proto-generate-web: node_modules $(BUF_BIN)
	$(BUF) generate --template buf.gen.web.yaml

node_modules: package.json pnpm-lock.yaml pnpm-workspace.yaml
	@command -v $(PNPM) >/dev/null 2>&1 || { echo "pnpm is required: https://pnpm.io/installation" >&2; exit 1; }
	$(PNPM) install --frozen-lockfile

lint: node_modules
	$(ESLINT) .

test: test-api test-web

test-api: build-web proto-generate-go
	$(GO) test -coverprofile=coverage.out ./...

test-web: check-web build-web
	$(PNPM) --filter @frostagent/web test

vet: build-web proto-generate-go
	$(GO) vet ./...

clean:
	rm -rf ./bin ./gen ./dist ./internal/frontend/dist ./.tools ./apps/web/dist

ci: check-web build test lint vet

build-frostctl:
	mkdir -p ./bin
	$(GO) build -ldflags="$(BUILD_LDFLAGS)" -o ./bin/frostctl$(GOEXE) ./cmd/frostctl

.PHONY: package
package: build-web proto-generate-go
	python3 scripts/package_backend.py
