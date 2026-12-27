.PHONY: build test test-e2e lint lint-fix lint-local bench bench-gopls

BINARY_NAME=golance

# Bump when go.mod's `go` directive changes. Used only by lint-local, which
# needs a stock Go SDK for `go/packages` loading (see lint-local below).
LINT_GO_VERSION := 1.26.4
# The toolchain the go command downloads for a `toolchain`/`go` directive is a
# complete SDK, so prefer it: it is already present after any build that
# resolved this version, and needs no network or write access outside the
# module cache. golang.org/dl (~/sdk) is the fallback when it is absent.
LINT_TOOLCHAIN_GOROOT := $(shell go env GOMODCACHE)/golang.org/toolchain@v0.0.1-go$(LINT_GO_VERSION).$(shell go env GOOS)-$(shell go env GOARCH)
LINT_DL_GOROOT := $(HOME)/sdk/go$(LINT_GO_VERSION)

build:
	go build -o $(BINARY_NAME) ./cmd/$(BINARY_NAME)

test:
	go test -race -short ./...

# GOLANCE_E2E=1 is what actually arms the suite (skipUnlessE2E); without it
# every TestE2E silently skips and this target tests nothing.
test-e2e:
	GOLANCE_E2E=1 go test -race -count=1 -run TestE2E -timeout 20m .

bench:
	go test -bench=. -benchmem -run=^$$ ./internal/store/...

# bench-gopls measures golance against gopls on the module at CORPUS (see
# internal/bench/goplsbench). GOLANCE defaults to a build of this tree. Both
# servers get their own home directory, so no existing cache is touched.
# BENCH_FLAGS is passed through, e.g. BENCH_FLAGS=-check.
CORPUS ?=
GOPLS ?= gopls
GOLANCE ?=
POSITIONS ?= 40
SEED ?= 1
BENCH_OUT ?= $(CURDIR)/bin/bench-gopls.json
BENCH_FLAGS ?=

bench-gopls:
	@test -n "$(CORPUS)" || { echo "usage: make bench-gopls CORPUS=/path/to/module"; exit 2; }
	@mkdir -p bin
	go build -o bin/goplsbench ./internal/bench/goplsbench
	$(if $(GOLANCE),,go build -o bin/$(BINARY_NAME) ./cmd/$(BINARY_NAME))
	bin/goplsbench -corpus "$(CORPUS)" \
		-server gopls="$(GOPLS)" -server golance="$(or $(GOLANCE),$(CURDIR)/bin/$(BINARY_NAME))" \
		-positions $(POSITIONS) -seed $(SEED) -out "$(BENCH_OUT)" $(BENCH_FLAGS)

lint:
	golangci-lint run ./...

lint-fix:
	golangci-lint run --fix ./...

# lint-local runs golangci-lint the same way CI does (golangci-lint-action
# with version: latest against go.mod's go directive), but forces a stock
# go$(LINT_GO_VERSION) toolchain for the go/packages loader.
#
# Why: golangci-lint shells out to `go list` to load packages. If your `go`
# in PATH is a non-release build (e.g. a `go1.27-devel` custom build), that
# call can fail with "no go files to analyze" even though the code is fine.
# Exporting GOROOT doesn't fix this on its own either: pairing an exported
# GOROOT with any other `go` binary breaks go/packages loading with
# "package unsafe is not in std (<toolchain>/src/unsafe)". The stock SDK
# must be selected via PATH alone, with GOTOOLCHAIN=local so `go` doesn't
# re-resolve a toolchain out from under us. Caches are isolated (fresh tmp
# dirs for GOCACHE and GOLANGCI_LINT_CACHE) because the shared caches carry
# build-cache entries from the devel toolchain that poison analysis under
# the stock one.
lint-local:
	@goroot="$(LINT_TOOLCHAIN_GOROOT)"; \
	if [ ! -x "$$goroot/bin/go" ]; then \
		goroot="$(LINT_DL_GOROOT)"; \
		if [ ! -x "$$goroot/bin/go" ]; then \
			echo "installing go$(LINT_GO_VERSION) SDK to $$goroot..."; \
			go install golang.org/dl/go$(LINT_GO_VERSION)@latest; \
			bindir="$$(go env GOBIN)"; \
			[ -n "$$bindir" ] || bindir="$$(go env GOPATH)/bin"; \
			"$$bindir/go$(LINT_GO_VERSION)" download; \
		fi; \
	fi; \
	echo "linting with stock go$(LINT_GO_VERSION) at $$goroot/bin"; \
	tmpbase="$$(mktemp -d "$${TMPDIR:-/tmp}/golance-lint-local.XXXXXX")"; \
	PATH="$$goroot/bin:$$PATH" GOTOOLCHAIN=local GOCACHE="$$tmpbase/gocache" GOLANGCI_LINT_CACHE="$$tmpbase/lintcache" golangci-lint run ./...
