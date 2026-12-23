.PHONY: vet-all test-root test-submodules test-all bench tidy

GOPROXY ?= direct
SUBMODULES := $(patsubst %/go.mod,%,$(wildcard */go.mod */*/go.mod))

vet-all:
	GOWORK=off GOPROXY=$(GOPROXY) go vet ./...
	@for mod in $(SUBMODULES); do \
		(cd $$mod && GOWORK=off GOPROXY=$(GOPROXY) go vet ./...) || exit 1; \
	done

test-root:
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
