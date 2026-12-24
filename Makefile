.PHONY: check-root-deps check-submodule-deps vet-all test-root test-submodules test-all bench tidy check-platforms test-release-dryrun check-release-manifests release-check

GO ?= go

GOPROXY ?= direct
CROSS_TARGETS ?= linux/amd64 linux/arm64 darwin/arm64 windows/amd64 windows/arm64
SUBMODULES := $(patsubst %/go.mod,%,$(wildcard */go.mod */*/go.mod))

vet-all:
	GOWORK=off GOPROXY=$(GOPROXY) "$(GO)" vet ./...
	@for mod in $(SUBMODULES); do \
		(cd $$mod && GOWORK=off GOPROXY=$(GOPROXY) "$(GO)" vet ./...) || exit 1; \
	done

# Compare identities, not a line count. Keep go list out of a pipeline so a
# broken graph cannot pass; exercise test-only imports without a go.work.
check-root-deps:
	GO="$(GO)" GOPROXY=$(GOPROXY) ./scripts/check-deps.sh root

check-submodule-deps:
	GO="$(GO)" GOPROXY=$(GOPROXY) ./scripts/check-deps.sh sysprobe

# Cross-compilation is not cross-platform test execution.
check-platforms:
	GO="$(GO)" GOPROXY=$(GOPROXY) ./scripts/check-platforms.sh $(CROSS_TARGETS)

# A synthetic local file proxy, not a real version or publication.
test-release-dryrun:
	GO="$(GO)" GOPROXY=off ./scripts/test-release-dryrun.sh

check-release-manifests:
	GO="$(GO)" ./scripts/check-release-manifests.sh

release-check: check-root-deps check-submodule-deps check-release-manifests test-release-dryrun

test-root: check-root-deps
	GOWORK=off GOPROXY=$(GOPROXY) "$(GO)" vet ./...
	GOWORK=off GOPROXY=$(GOPROXY) "$(GO)" test -race -count=1 ./...

test-submodules: check-submodule-deps
	@for mod in $(SUBMODULES); do \
		(cd $$mod && GOWORK=off GOPROXY=$(GOPROXY) "$(GO)" vet ./... && GOWORK=off GOPROXY=$(GOPROXY) "$(GO)" test -race -count=1 ./...) || exit 1; \
	done

test-all: test-root test-submodules

bench:
	GOWORK=off GOPROXY=$(GOPROXY) "$(GO)" test -run '^$$' -bench . -benchmem ./...

tidy:
	GOWORK=off GOPROXY=$(GOPROXY) "$(GO)" mod tidy
	@for mod in $(SUBMODULES); do \
		(cd $$mod && GOWORK=off GOPROXY=$(GOPROXY) "$(GO)" mod tidy) || exit 1; \
	done
