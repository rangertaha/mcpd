# mcpd — build & quality targets

BINARY      := mcpd
PKG         := ./cmd/mcpd
MODULE      := github.com/rangertaha/mcpd
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT      ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
COMPILED    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS     := -ldflags "-X $(MODULE)/internal.VERSION=$(VERSION) -X $(MODULE)/internal.COMMIT=$(COMMIT) -X $(MODULE)/internal.COMPILED=$(COMPILED)"
GOFILES     := $(shell find . -name '*.go' -not -path './vendor/*')
# Fuzz time per fuzzer (local only, never in CI).
FUZZTIME    ?= 30s
# Release bump. With svu installed, the next version is computed from
# conventional-commit history; override with BUMP=major|minor|patch or TAG=vX.Y.Z.
# The first release is v0.0.1.
BUMP        ?=
# Tools resolve from PATH, else the Go install dir (GOBIN or GOPATH/bin).
GOPATH_BIN  := $(if $(shell go env GOBIN),$(shell go env GOBIN),$(shell go env GOPATH)/bin)
STATICCHECK ?= $(shell command -v staticcheck 2>/dev/null || echo $(GOPATH_BIN)/staticcheck)
GORELEASER ?= $(shell command -v goreleaser 2>/dev/null || echo $(GOPATH_BIN)/goreleaser)
SVU         ?= $(shell command -v svu 2>/dev/null || echo $(GOPATH_BIN)/svu)
SHELL       := /usr/bin/env bash

# The fuzzers, as package:Fuzzer.
FUZZERS := catalog:FuzzShorthand cli:FuzzPick connect:FuzzParseForward \
	connect:FuzzSocksHandshake dataprovider:FuzzOneQuery engine:FuzzEval \
	engine:FuzzSpec k8scon:FuzzParse wincon:FuzzPSQuote wincon:FuzzSplitCwd

.DEFAULT_GOAL := help

.PHONY: help all check build install test race cover vet lint fmt fmt-check fuzz \
	tidy clean run serve version next bump snapshot release-check deb rpm diagrams hooks \
	goreleaser-installed

## help: show this list of targets
help:
	@awk 'BEGIN {printf "\nUsage:\n  make <target>\n\nTargets:\n"} /^## / {doc = substr($$0, 4); sub(/^[^:]*: /, "", doc); next} /^[a-zA-Z0-9_.-]+:/ {if (doc != "") {split($$1, t, ":"); printf "  %-14s %s\n", t[1], doc; doc = ""}}' $(MAKEFILE_LIST)

## all: run the checks, then build
all: check build

## check: the CI gate: fmt-check, vet, lint and race
check: fmt-check vet lint race

## build: compile mcpd into ./bin
build:
	@mkdir -p bin
	go build -trimpath $(LDFLAGS) -o bin/$(BINARY) $(PKG)

## install: install mcpd into $GOBIN
install:
	go install -trimpath $(LDFLAGS) $(PKG)

## test: run the tests with the race detector
test:
	go test -race ./...

## race: run the tests with the race detector, three times
race:
	go test -race -count=3 ./...

## cover: run the tests and print total coverage
cover:
	go test -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

## vet: run go vet
vet:
	go vet ./...

## lint: run staticcheck and mcpd's own checks (internal/lint)
lint:
	@command -v $(STATICCHECK) >/dev/null 2>&1 || { echo "staticcheck not found. Install: go install honnef.co/go/tools/cmd/staticcheck@latest"; exit 1; }
	$(STATICCHECK) ./...
	go run ./internal/lint/mcpdlint ./...

## fmt: format all Go files
fmt:
	gofmt -w $(GOFILES)

## fmt-check: fail if any file is not gofmt-clean
fmt-check:
	@out=$$(gofmt -l $(GOFILES)); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

## fuzz: run every fuzzer for FUZZTIME (local only)
fuzz:
	@set -e; for f in $(FUZZERS); do \
	  pkg=$${f%%:*}; name=$${f##*:}; \
	  echo "fuzz $$pkg $$name ($(FUZZTIME))"; \
	  go test -run '^$$' -fuzz "^$$name\$$" -fuzztime $(FUZZTIME) ./internal/$$pkg; \
	done

## hooks: use scripts/hooks (pre-push runs the gate; see CONTRIBUTING)
hooks:
	git config core.hooksPath scripts/hooks
	@echo "hooks installed from scripts/hooks"

## tidy: tidy go.mod and go.sum
tidy:
	go mod tidy

## clean: remove build output
clean:
	rm -rf bin dist coverage.out

## run: build, then run mcpd with ARGS
run: build
	./bin/$(BINARY) $(ARGS)

## serve: build, then run the daemon in the foreground
serve: build
	./bin/$(BINARY) serve

## version: print the version build and install embed
version:
	@echo $(VERSION)

## next: print the next version (no tag); honors BUMP
next:
	@if [ -z "$$(git tag -l 'v*')" ] && [ -z "$(BUMP)" ]; then echo v0.0.1; exit 0; fi; \
	command -v $(SVU) >/dev/null 2>&1 || { echo "svu not found. Install: go install github.com/caarlos0/svu/v3@latest"; exit 1; }; \
	if [ -n "$(BUMP)" ]; then $(SVU) $(BUMP); else $(SVU) next; fi

## bump: tag a release on main (BUMP=... or TAG=vX.Y.Z)
bump:
	@test -z "$$(git status --porcelain)" || { echo "working tree is dirty; commit or stash first"; exit 1; }
	@test "$$(git rev-parse --abbrev-ref HEAD)" = main || { echo "releases are tagged on main only"; exit 1; }
	@git fetch -q origin main && test "$$(git rev-parse HEAD)" = "$$(git rev-parse origin/main)" || { echo "main is not up to date with origin/main; pull or push first"; exit 1; }
	@latest=$$(git describe --tags --abbrev=0 --match 'v*' 2>/dev/null || echo v0.0.0); \
	if [ -n "$(TAG)" ]; then \
	  new="$(TAG)"; \
	elif [ "$$latest" = v0.0.0 ] && [ -z "$(BUMP)" ]; then \
	  new=v0.0.1; \
	elif command -v $(SVU) >/dev/null 2>&1; then \
	  if [ -n "$(BUMP)" ]; then new=$$($(SVU) $(BUMP)); else new=$$($(SVU) next); fi; \
	else \
	  echo "svu not found; computing a $(or $(BUMP),patch) bump. Install svu for conventional-commit versioning: go install github.com/caarlos0/svu/v3@latest"; \
	  ver=$${latest#v}; maj=$${ver%%.*}; rest=$${ver#*.}; min=$${rest%%.*}; pat=$${rest##*.}; \
	  case "$(or $(BUMP),patch)" in \
	    major) maj=$$((maj+1)); min=0; pat=0;; \
	    minor) min=$$((min+1)); pat=0;; \
	    patch) pat=$$((pat+1));; \
	    *) echo "BUMP must be major, minor, or patch (got '$(BUMP)')"; exit 1;; \
	  esac; \
	  new="v$$maj.$$min.$$pat"; \
	fi; \
	case "$$new" in v[0-9]*.[0-9]*.[0-9]*) ;; *) echo "version must look like vX.Y.Z (got '$$new')"; exit 1;; esac; \
	git rev-parse -q --verify "refs/tags/$$new" >/dev/null && { echo "tag $$new already exists"; exit 1; }; \
	echo "Bumping $$latest -> $$new"; \
	git tag -a "$$new" -m "Release $$new"; \
	echo "Created tag $$new. Push it, then start the release workflow on it:"; \
	echo "  git push origin $$new"; \
	echo "  gh workflow run release.yml --ref $$new -f tag=$$new"

## diagrams: draw docs/diagrams/*.svg from their sources (Graphviz)
diagrams:
	./scripts/diagrams.sh

## snapshot: build release archives, deb and rpm packages into dist/ (nothing is published)
snapshot: goreleaser-installed
	$(GORELEASER) release --snapshot --clean --skip=publish

## release-check: validate .goreleaser.yaml and the systemd unit
release-check: goreleaser-installed
	$(GORELEASER) check
	@if command -v systemd-analyze >/dev/null 2>&1; then \
		systemd-analyze verify packaging/systemd/mcpd.service 2>&1 | grep -v 'is not executable' || true; \
	fi

## deb: build the .deb packages (snapshot) into dist/
deb: snapshot
	@ls dist/*.deb

## rpm: build the .rpm packages (snapshot) into dist/
rpm: snapshot
	@ls dist/*.rpm

goreleaser-installed:
	@test -x "$(GORELEASER)" || { echo "goreleaser not found. Install: go install github.com/goreleaser/goreleaser/v2@latest"; exit 1; }
