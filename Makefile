#!/usr/bin/make -f

# This branch builds the era binary of the genesis sync for terra core
# v0.5.5-oracle, the version columbus-5 launched with: its cosmos-sdk,
# tendermint and wasmvm are pinned in go.mod to exactly what that release
# linked. It is built once and carried to a machine that has no checkout, so
# the identity is stamped in rather than derived at runtime.
#
# ERA and WASMVM come from the module graph, never written here: the era a binary
# executes is the core version it links, and a label that is not derived
# from the build can disagree with it (the branch this one came from said
# "v0.5.x" and linked v0.5.22).
# Resolved through the module graph, not read off go.mod: under a go 1.16
# go.mod, an indirect dependency another module already requires is not listed.
ERA := $(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' github.com/terra-money/core 2>/dev/null)
WASMVM := $(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' github.com/CosmWasm/wasmvm 2>/dev/null)
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT := $(shell git log -1 --format='%H' 2>/dev/null || echo unknown)
GO_VERSION := $(shell grep -E '^go [0-9]+\.[0-9]+' go.mod | cut -d ' ' -f 2)
DOCKER := $(shell which docker)
BUILDDIR ?= $(CURDIR)/build

BINARY := mantlemint-$(ERA)-$(shell git rev-parse --short=7 HEAD 2>/dev/null || echo unknown)

LDFLAGS := -X main.Version=$(VERSION) -X main.Commit=$(COMMIT)

# build/ is also a directory; without .PHONY make treats "build" as up to date
# and silently skips it after the first run.
.PHONY: build build-static install clean version go.sum test

build: go.sum
ifeq ($(OS),Windows_NT)
	exit 1
else
	go build -mod=readonly -ldflags "$(LDFLAGS)" $(BUILD_FLAGS) -o $(BUILDDIR)/mantlemint .
endif

# The artifact an operator actually runs: statically linked, no libc on the
# target, extracted from the image.
build-static:
	@test -n "$(ERA)" -a -n "$(WASMVM)" || (echo "cannot resolve the era or the wasmvm version from the module graph (is go installed?)"; exit 1)
	mkdir -p $(BUILDDIR)
	$(DOCKER) buildx build \
		--build-arg GIT_VERSION=$(VERSION) \
		--build-arg GIT_COMMIT=$(COMMIT) \
		--build-arg WASMVM_VERSION=$(WASMVM) \
		--tag terramoney/mantlemint:era-$(ERA) \
		--load \
		-f Dockerfile .
	$(DOCKER) rm -f mantlemint-era-extract || true
	$(DOCKER) create --name mantlemint-era-extract terramoney/mantlemint:era-$(ERA)
	$(DOCKER) cp mantlemint-era-extract:/usr/local/bin/mantlemint $(BUILDDIR)/$(BINARY)
	$(DOCKER) rm -f mantlemint-era-extract
	cd $(BUILDDIR) && sha256sum $(BINARY) > $(BINARY).sha256
	go version -m $(BUILDDIR)/$(BINARY) > $(BUILDDIR)/$(BINARY).buildinfo
	@echo "built $(BUILDDIR)/$(BINARY) (era $(ERA), wasmvm $(WASMVM)) from $(COMMIT)"

version:
	@echo "era     $(ERA)"
	@echo "wasmvm  $(WASMVM)"
	@echo "binary  $(BINARY)"
	@echo "version $(VERSION)"
	@echo "commit  $(COMMIT)"
	@echo "go      $(GO_VERSION)"

install: go.sum
	go install -mod=readonly -ldflags "$(LDFLAGS)" $(BUILD_FLAGS) ./

# The timeout keeps a hung test from hanging the target; a deadlocked test
# fails with a goroutine dump instead.
test:
	go test -mod=readonly -timeout 10m ./...

go.sum: go.mod
	@echo "--> Ensure dependencies have not been modified"
	@go mod verify

clean:
	rm -rf $(BUILDDIR)/
