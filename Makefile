SHELL := /usr/bin/env bash
.SHELLFLAGS := -euo pipefail -c

BIN_DIR := bin
BINARY := $(BIN_DIR)/faber-controller
CMD_PKG := ./cmd/faber-controller

CONTROLLER_GEN ?= controller-gen
GOLANGCI_LINT ?= golangci-lint
GO ?= go
PNPM ?= pnpm
UI_WEB_DIR := internal/ui/web

.PHONY: all ui-build build build-linux-arm64 build-linux-amd64 generate manifests vet fmt test test-race lint tidy clean

all: generate manifests ui-build vet test-race build

ui-build:
	cd $(UI_WEB_DIR) && $(PNPM) install --frozen-lockfile && $(PNPM) run build

build:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -o $(BINARY) $(CMD_PKG)

build-linux-arm64:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -o $(BINARY)-linux-arm64 $(CMD_PKG)

build-linux-amd64:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -o $(BINARY)-linux-amd64 $(CMD_PKG)

generate:
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./api/..."

manifests:
	$(CONTROLLER_GEN) crd rbac:roleName=faber-manager-role paths="./api/..." output:crd:artifacts:config=config/crd/bases

fmt:
	$(GO) fmt ./...

vet:
	$(GO) vet ./...

test:
	$(GO) test ./...

test-race:
	$(GO) test -race ./...

lint:
	$(GOLANGCI_LINT) run ./...

tidy:
	$(GO) mod tidy

clean:
	rm -rf $(BIN_DIR)
