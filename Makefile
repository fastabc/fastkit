.DEFAULT_GOAL := test-all
SHELL := /bin/bash
.DELETE_ON_ERROR:

# Ignore personal workspaces and never download another Go toolchain automatically.
export GOWORK := off
export GOTOOLCHAIN := local

GO ?= go
# Local diagnostics skip comparison by default. Release qualification must
# explicitly select the verified published base for each SDK.
BASE ?= none
API_VERSION ?= next-patch
API_TARGET ?= all
API_BASE_POLICY ?=
API_PREFETCH ?= 0
API_SKIP_PIN_ONLY ?= 0
API_JOBS ?= 0

RELEASE_SHA ?=
# A newer project toolchain can compile the pinned apidiff tool while Go floor
# consumers are still built with GO. Override FASTRELEASE_APIDIFF for offline use.
API_GO ?= $(GO)

FASTRELEASE ?= fastrelease
FASTRELEASE_POLICY_PATH ?= tools/release-policy.json
FASTRELEASE_VERSION ?= auto
FASTRELEASE_TARGET ?= all
FASTRELEASE_DOCS_VERSION ?= v0.5.0
FR_SOURCE = --repo . --policy-path "$(FASTRELEASE_POLICY_PATH)" --ref "$(or $(RELEASE_SHA),HEAD)"
FR_TARGET = $(if $(filter match-go,$(FASTRELEASE_TARGET)),--match-go,--target "$(FASTRELEASE_TARGET)")
FASTRELEASE_TAG ?=
FASTRELEASE_APIDIFF ?=
GOLANGCI_LINT ?= go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
MODULES ?=
CROSS_TARGETS ?= linux/amd64 linux/arm64 darwin/arm64 windows/amd64 windows/arm64
SUBMODULES := $(patsubst %/go.mod,%,$(wildcard */go.mod */*/go.mod))

.PHONY: help check-root-deps check-submodule-deps deps-check purity-check vet-all test-root test-submodules test-all \
        lint fmt-check docs-check tidy tidy-check tools-check test-tools check \
        bench bench-guard vulnerabilities check-platforms module-matrix api-check \
        release-check fastrelease-check fastrelease-plan fastrelease-status \
        fastrelease-source fastrelease-staged fastrelease-verify release-docs release-notes release-imports release-closure release-tidy

help:
	@cat tools/README.md

vet-all:
	GO="$(GO)" python3 -B tools/fk.py modules vet $(MODULES)

# Compare identities, not a line count. Keep go list out of a pipeline so a
# broken graph cannot pass; exercise test-only imports without a go.work.
check-root-deps:
	GO="$(GO)" ./tools/check-deps.sh root

check-submodule-deps:
	GO="$(GO)" ./tools/check-deps.sh sysprobe
	@if [ -f geo/go.mod ]; then GO="$(GO)" ./tools/check-deps.sh geo; fi
	@if [ -f objstore/bbolt/go.mod ]; then GO="$(GO)" ./tools/check-deps.sh bbolt; fi
	@if [ -f objstore/etcd/go.mod ]; then GO="$(GO)" ./tools/check-deps.sh etcd; fi
	GO="$(GO)" ./tools/check-deps.sh otel

deps-check:
	GO="$(GO)" python3 -B tools/fk.py repo deps $(SUBMODULES)

purity-check:
	python3 -B tools/fk.py repo purity

# Cross-compilation is not cross-platform test execution.
check-platforms:
	GO="$(GO)" ./tools/check-platforms.sh $(CROSS_TARGETS)

test-root: check-root-deps
	"$(GO)" vet -mod=readonly ./...
	"$(GO)" test -mod=readonly -race -count=1 ./...

test-submodules: check-submodule-deps
	GO="$(GO)" python3 -B tools/fk.py modules vet $(SUBMODULES)
	GO="$(GO)" python3 -B tools/fk.py modules test $(SUBMODULES)

test-all: test-root test-submodules

lint:
	GO="$(GO)" python3 -B tools/fk.py modules lint $(MODULES) -- $(GOLANGCI_LINT)

fmt-check:
	GO="$(GO)" python3 -B tools/fk.py repo fmt $(GOLANGCI_LINT)

docs-check:
	python3 -B tools/doc_links.py

tools-check:
	python3 -B -c 'import pathlib; [compile(p.read_bytes(), str(p), "exec") for p in sorted(pathlib.Path("tools").glob("**/*.py"))]'
	@for script in tools/*.sh; do sh -n "$$script" || exit 1; done
	actionlint

test-tools:
	python3 -B -m unittest discover -s tools/tests -v

tidy:
	GO="$(GO)" python3 -B tools/fk.py modules tidy $(MODULES)

tidy-check:
	GO="$(GO)" python3 -B tools/fk.py modules tidy-check $(MODULES)

check: fmt-check deps-check purity-check docs-check tidy-check test-tools

bench:
	"$(GO)" test -mod=readonly -run '^$$' -bench . -benchmem ./...

bench-guard:
	GO="$(GO)" python3 -B tools/fk.py bench-guard

vulnerabilities:
	GO="$(GO)" python3 -B tools/fk.py vuln

module-matrix:
	@"$(FASTRELEASE)" modules --repo . --policy-path "$(FASTRELEASE_POLICY_PATH)" --ref "$(or $(RELEASE_SHA),HEAD)" --format github-matrix --role sdk

api-check:
	@set -e; if [ "$(BASE)" = "none" ]; then \
		echo "api-check: skipped (BASE=none; previous SDK compatibility was not evaluated)"; \
	else \
		if [ "$(API_PREFETCH)" = "1" ]; then \
			"$(FASTRELEASE)" prefetch --repo . --policy-path "$(FASTRELEASE_POLICY_PATH)" $(if $(RELEASE_SHA),--ref "$(RELEASE_SHA)") \
				$(if $(API_BASE_POLICY),,--base "$(BASE)") \
				$(if $(API_TARGET),--target "$(API_TARGET)",--target all) --network --go "$(GO)"; \
		fi; \
		"$(FASTRELEASE)" api-check --repo . --policy-path "$(FASTRELEASE_POLICY_PATH)" $(if $(RELEASE_SHA),--ref "$(RELEASE_SHA)") \
			$(if $(API_BASE_POLICY),--base-policy "$(API_BASE_POLICY)") \
			--base "$(BASE)" --version "$(API_VERSION)" \
			$(if $(API_TARGET),--target "$(API_TARGET)") \
			$(if $(filter-out 0,$(API_JOBS)),--jobs "$(API_JOBS)") \
			$(if $(filter 1,$(API_SKIP_PIN_ONLY)),--skip-pin-only) \
			$(if $(FASTRELEASE_APIDIFF),--apidiff "$(FASTRELEASE_APIDIFF)",--tool-network) \
			--trust-source --go "$(GO)"; \
	fi

# Qualification is intentionally sequential: reject an unfrozen/ambiguous
# candidate before prefetch or fixture execution. Never accept diagnostic skips.
release-check:
	@python3 -B tools/release_guard.py qualify "$(FASTRELEASE_TARGET)" --sha "$(RELEASE_SHA)" --base "$(BASE)" --version "$(FASTRELEASE_VERSION)"
	@$(MAKE) api-check FASTRELEASE_POLICY_PATH=tools/release-policy.json GO="$(API_GO)" API_TARGET="$(FASTRELEASE_TARGET)" API_VERSION="$(FASTRELEASE_VERSION)" API_SKIP_PIN_ONLY=0 API_BASE_POLICY=
	@set -eu; target="$(FASTRELEASE_TARGET)"; \
		floor="$$(awk '$$1 == "go" { print $$2 }' "$$target/go.mod")"; active="$$("$(GO)" env GOVERSION)"; \
		if [ "$$active" != "go$$floor" ]; then echo "release-check: $$target requires exact Go $$floor, got $$active" >&2; exit 1; fi; \
		case "$$target" in .) name=root ;; *) name="$${target##*/}" ;; esac; \
		FASTKIT_ROOT_MODE=pinned GO="$(GO)" ./tools/check-deps.sh "$$name"; \
		FASTKIT_ROOT_MODE=pinned GO="$(GO)" python3 -B tools/fk.py modules tidy-check "$$target"; \
		FASTKIT_ROOT_MODE=pinned GO="$(GO)" python3 -B tools/fk.py modules vet "$$target"; \
		FASTKIT_ROOT_MODE=pinned GO="$(GO)" python3 -B tools/fk.py modules test "$$target"
	@$(MAKE) release-docs release-notes release-imports FASTRELEASE_POLICY_PATH=tools/release-policy.json FASTRELEASE_DOCS_VERSION="$(FASTRELEASE_VERSION)"
	@$(MAKE) release-tidy fastrelease-staged FASTRELEASE_POLICY_PATH=tools/release-policy.json
	@python3 -B tools/release_guard.py qualify "$(FASTRELEASE_TARGET)" --sha "$(RELEASE_SHA)" --base "$(BASE)" --version "$(FASTRELEASE_VERSION)"

fastrelease-check:
	@"$(FASTRELEASE)" check --repo . --policy-path "$(FASTRELEASE_POLICY_PATH)" \
		$(if $(filter-out all match-go,$(FASTRELEASE_TARGET)),--target "$(FASTRELEASE_TARGET)") \
		$(if $(filter 1,$(PUBLISHED)),--published --version "$(VERSION)",--ref "$(or $(RELEASE_SHA),HEAD)" $(if $(filter 1,$(RELEASE_CHECK)),--staged --version "$(FASTRELEASE_VERSION)"))

fastrelease-plan:
	@"$(FASTRELEASE)" plan --repo . --policy-path "$(FASTRELEASE_POLICY_PATH)" \
		--version "$(FASTRELEASE_VERSION)" \
		$(if $(filter-out all match-go,$(FASTRELEASE_TARGET)),--target "$(FASTRELEASE_TARGET)")

fastrelease-status:
	@"$(FASTRELEASE)" status --repo . --policy-path "$(FASTRELEASE_POLICY_PATH)" \
		--version "$(FASTRELEASE_VERSION)" \
		$(if $(filter-out all match-go,$(FASTRELEASE_TARGET)),--target "$(FASTRELEASE_TARGET)")

# CI/PR rehearsal is not a publishable candidate. Formal staged selection binds
# existing predecessors to exact published tags and both verified Go sums.
fastrelease-source:
	@"$(FASTRELEASE)" qualify $(FR_SOURCE) $(FR_TARGET) --version auto --source-mode --network --trust-fixtures --go "$(GO)"

fastrelease-staged:
	@"$(FASTRELEASE)" qualify $(FR_SOURCE) $(FR_TARGET) --version "$(FASTRELEASE_VERSION)" --staged --network --trust-fixtures --go "$(GO)"

release-tidy:
	@"$(FASTRELEASE)" tidy check $(FR_SOURCE) $(FR_TARGET) --version "$(FASTRELEASE_VERSION)" --staged --network --trust-source --go "$(GO)"

release-imports:
	@"$(FASTRELEASE)" check imports $(FR_SOURCE) --tests

release-closure:
	@"$(FASTRELEASE)" check closure $(FR_SOURCE) --profile root --trust-source --go "$(GO)"

release-docs:
	@"$(FASTRELEASE)" docs check $(FR_SOURCE) --version "$(FASTRELEASE_DOCS_VERSION)"

release-notes:
	@"$(FASTRELEASE)" notes extract $(FR_SOURCE) --version "$(FASTRELEASE_DOCS_VERSION)" --component all

# Published tags, not HEAD. --tag selects one module and is never combined with
# version/targets. Normal version-based verification binds its own evidence.
fastrelease-verify:
	@if [ -n "$(FASTRELEASE_TAG)" ]; then \
		"$(FASTRELEASE)" verify --repo . --policy-path "$(FASTRELEASE_POLICY_PATH)" --tag "$(FASTRELEASE_TAG)" --published --network --trust-fixtures --go "$(GO)"; \
	else \
		"$(FASTRELEASE)" qualify --repo . --policy-path "$(FASTRELEASE_POLICY_PATH)" --version "$(VERSION)" $(FR_TARGET) --published --network --trust-fixtures --go "$(GO)"; \
	fi
