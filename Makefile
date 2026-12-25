.PHONY: check-root-deps check-submodule-deps vet-all test-root test-submodules test-all bench tidy check-platforms release-check fastrelease-check fastrelease-plan fastrelease-prefetch fastrelease-candidate

GO ?= go
FASTRELEASE ?= fastrelease
FASTRELEASE_POLICY_PATH ?= tools/release-policy.json
FASTRELEASE_VERSION ?= auto
FASTRELEASE_TARGET ?= all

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
	GO="$(GO)" GOPROXY=$(GOPROXY) ./tools/check-deps.sh root

check-submodule-deps:
	GO="$(GO)" GOPROXY=$(GOPROXY) ./tools/check-deps.sh sysprobe

# Cross-compilation is not cross-platform test execution.
check-platforms:
	GO="$(GO)" GOPROXY=$(GOPROXY) ./tools/check-platforms.sh $(CROSS_TARGETS)

# Read-only release gates via fastrelease (reads committed HEAD policy).
release-check: check-root-deps check-submodule-deps fastrelease-check fastrelease-candidate

fastrelease-check:
	@GOWORK=off GOTOOLCHAIN=local "$(FASTRELEASE)" check --repo . --policy-path "$(FASTRELEASE_POLICY_PATH)"

fastrelease-plan:
	@GOWORK=off GOTOOLCHAIN=local "$(FASTRELEASE)" plan --repo . --policy-path "$(FASTRELEASE_POLICY_PATH)" --version "$(FASTRELEASE_VERSION)" $(if $(filter-out all,$(FASTRELEASE_TARGET)),--target "$(FASTRELEASE_TARGET)")

fastrelease-prefetch:
	@GOWORK=off GOTOOLCHAIN=local "$(FASTRELEASE)" prefetch --repo . --policy-path "$(FASTRELEASE_POLICY_PATH)" --network --go "$(GO)"

fastrelease-candidate:
	@GOWORK=off GOTOOLCHAIN=local "$(FASTRELEASE)" candidate --repo . --policy-path "$(FASTRELEASE_POLICY_PATH)" --version "$(FASTRELEASE_VERSION)" --target "$(FASTRELEASE_TARGET)" --trust-fixtures --go "$(GO)"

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
