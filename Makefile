# kiro-anthropic-proxy build automation.
#
# Common targets:
#   make build      compile ./kiro-anthropic-proxy (version stamped from git)
#   make test       run the full test suite with the race detector
#   make vet        run go vet
#   make fmt        gofmt every first-party Go file
#   make lint       run golangci-lint
#   make run        run the proxy in the foreground
#   make install-service / uninstall-service   manage the launchd agent via ops.sh
#   make sync-dsh   inject the kiro-local provider into ~/.dsh profiles
#   make clean      remove local build artifacts

SHELL := /bin/bash

GO ?= go
BINARY ?= kiro-anthropic-proxy
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.buildVersion=$(VERSION)
GOFILES := $(shell find . -name '*.go' -not -path './refs/*' -not -path './vendor/*' -not -path './.git/*')
# Override with `make LINT=...`; := avoids GNU make's built-in LINT=lint.
LINT := golangci-lint
ARGS ?=

.PHONY: build test vet fmt lint run install-service uninstall-service sync-dsh clean

build:
	$(GO) build -ldflags "$(LDFLAGS)" -o $(BINARY) .

test:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -w $(GOFILES)

lint:
	@command -v $(LINT) >/dev/null 2>&1 || { \
		echo "golangci-lint not found; install it or run 'make vet' instead" >&2; exit 1; \
	}
	$(LINT) run --config .golangci.yml ./...

run:
	$(GO) run . $(ARGS)

install-service: build
	./ops.sh install

uninstall-service:
	./ops.sh uninstall

sync-dsh:
	./scripts/sync-dsh-profiles.sh $(ARGS)

clean:
	rm -f $(BINARY) coverage.out
	rm -rf dist
