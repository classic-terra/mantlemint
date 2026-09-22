#!/usr/bin/make -f

# This branch builds the era-1 binary of the genesis sync: terra core v0.5.x,
# tendermint 0.34, cosmos-sdk 0.44. It is built once and carried to a machine
# that has no checkout, so the identity is stamped in rather than derived at
# runtime.
ERA := v0.5.x
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT := $(shell git log -1 --format='%H' 2>/dev/null || echo unknown)
GO_VERSION := $(shell grep -E '^go [0-9]+\.[0-9]+' go.mod | cut -d ' ' -f 2)
DOCKER := $(shell which docker)
BUILDDIR ?= $(CURDIR)/build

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
	mkdir -p $(BUILDDIR)
	$(DOCKER) buildx build \
		--build-arg GIT_VERSION=$(VERSION) \
		--build-arg GIT_COMMIT=$(COMMIT) \
		--tag terramoney/mantlemint:era-$(ERA) \
		--load \
		-f Dockerfile .
	$(DOCKER) rm -f mantlemint-era-extract || true
	$(DOCKER) create --name mantlemint-era-extract terramoney/mantlemint:era-$(ERA)
	$(DOCKER) cp mantlemint-era-extract:/usr/local/bin/mantlemint $(BUILDDIR)/mantlemint-era-$(ERA)
	$(DOCKER) rm -f mantlemint-era-extract
	@echo "built $(BUILDDIR)/mantlemint-era-$(ERA) from $(COMMIT)"

version:
	@echo "era     $(ERA)"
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
