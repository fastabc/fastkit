.PHONY: check-root-deps vet-all test-root test-submodules test-all bench tidy

GOPROXY ?= direct
SUBMODULES := $(patsubst %/go.mod,%,$(wildcard */go.mod */*/go.mod))

vet-all:
	GOWORK=off GOPROXY=$(GOPROXY) go vet ./...
	@for mod in $(SUBMODULES); do \
		(cd $$mod && GOWORK=off GOPROXY=$(GOPROXY) go vet ./...) || exit 1; \
	done

# Compare identities, not a line count. Keep go list out of a pipeline so a
# broken graph cannot pass; exercise test-only imports without a go.work.
check-root-deps:
	@set -eu; mods=$$(GOWORK=off GOPROXY=$(GOPROXY) go list -mod=readonly -m -f '{{.Path}}' all); \
		test "$$mods" = github.com/fastabc/fastkit || { printf 'unexpected root module graph:\n%s\n' "$$mods" >&2; exit 1; }; \
		GOWORK=off GOPROXY=$(GOPROXY) go list -mod=readonly -deps -test ./... >/dev/null

test-root: check-root-deps
	GOWORK=off GOPROXY=$(GOPROXY) go vet ./...
	GOWORK=off GOPROXY=$(GOPROXY) go test -race -count=1 ./...

test-submodules:
	@for mod in $(SUBMODULES); do \
		(cd $$mod && GOWORK=off GOPROXY=$(GOPROXY) go vet ./... && GOWORK=off GOPROXY=$(GOPROXY) go test -race -count=1 ./...) || exit 1; \
	done

test-all: test-root test-submodules

bench:
	GOWORK=off GOPROXY=$(GOPROXY) go test -run '^$$' -bench . -benchmem ./...

tidy:
	GOWORK=off GOPROXY=$(GOPROXY) go mod tidy
	@for mod in $(SUBMODULES); do \
		(cd $$mod && GOWORK=off GOPROXY=$(GOPROXY) go mod tidy) || exit 1; \
	done
