# kiro2anthropic build automation.
#
# Common targets:
#   make build      compile ./kiro2anthropic (version stamped from git)
#   make test       run the full test suite with the race detector
#   make vet        run go vet
#   make fmt        gofmt every first-party Go file
#   make lint       run golangci-lint
#   make run        run the proxy in the foreground
#   make install-service / uninstall-service   manage the launchd agent via ops.sh
#   make clean      remove local build artifacts

SHELL := /bin/bash

GO ?= go
BINARY ?= kiro2anthropic
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.buildVersion=$(VERSION)
GOFILES := $(shell find . -name '*.go' -not -path './refs/*' -not -path './vendor/*' -not -path './.git/*')
# Override with `make LINT=...`; := avoids GNU make's built-in LINT=lint.
LINT := golangci-lint
ARGS ?=

.PHONY: build test vet fmt lint run install-service uninstall-service refs refs-clean stats clean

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


# stats reports the two numbers that decide whether this service stays a plain
# binary: resident memory of the running process and the binary size.
stats:
	@PID=$$(lsof -nP -iTCP:18789 -sTCP:LISTEN -t 2>/dev/null | head -n1); \
	if [ -n "$$PID" ]; then \
	  RSS_KB=$$(ps -o rss= -p "$$PID" | tr -d ' '); \
	  echo "running  pid=$$PID  rss=$$((RSS_KB / 1024)) MB"; \
	else \
	  echo "service not running  (./ops.sh status)"; \
	fi; \
	if [ -f $(BINARY) ]; then \
	  echo "binary   $(BINARY)  size=$$(du -h $(BINARY) | cut -f1)"; \
	fi; \
	echo "budget   idle RSS < 40 MB; deploy = Go binary + launchd, never a container"

# check-refs verifies, rather than asserts, that no run of 5+ normalised lines
# is shared with the read-only clones under refs/. Skips cleanly when refs/ is
# absent, so it is safe in CI.
check-refs:
	@if [ -d refs ]; then \
	  python3 scripts/check-refs-similarity.py; \
	else \
	  echo "refs/ not present - skipping similarity check"; \
	fi

# refs/ holds read-only reference clones (Kiro-Go, codex2api). They are
# gitignored and never built, but they are large: drop them once the protocol
# details have been ported.
refs:
	@if [ -d refs ]; then \
		du -sh refs; ls refs; \
	else \
		echo "refs/ not present"; \
	fi

refs-clean:
	@if [ -d refs ]; then \
		du -sh refs; \
		rm -rf refs; \
		echo "removed refs/ (re-clone with: git clone --depth 1 <repo> refs/<name>)"; \
	else \
		echo "refs/ already absent"; \
	fi

clean:
	rm -f $(BINARY) coverage.out
	rm -rf dist
