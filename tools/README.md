# Repository tooling

Run Make targets from the repository root. `python3 -B tools/fk.py --help` lists
the underlying repository execution commands (Python 3.9+ standard library, Git,
and Go). All checks disable personal workspaces (`GOWORK=off`) and automatic
toolchain downloads (`GOTOOLCHAIN=local`). Read-only module discovery, release
topology planning, tag status, isolated SDK candidate qualification, and API
compatibility checks run via `fastrelease` ([release-policy.json](release-policy.json)).

For local Go commands, use direct dependency downloads with checksum verification
enabled:

```sh
export GOPROXY=direct
```

CI respects Go's default `GOPROXY` so runner builds remain fast and deterministic.
Pass `GOPROXY=off` explicitly (for example, `make GOPROXY=off test-all`)
when verifying offline gates against a warmed module cache. Qualify each release
target with its exact Go floor and the intended candidate version as described below.

## Development

| Command | Scope |
| --- | --- |
| `make test-root` | Dependency boundary check, `go vet`, and race tests for the root module |
| `make test-submodules` | Dependency boundary check, `go vet`, and race tests for all submodules (`automem/sysprobe`, `geo`, `objstore/bbolt`, `objstore/etcd`, `observe/otel`) |
| `make test-all` | Run both `test-root` and `test-submodules` |
| `make vet-all` | Run `go vet` across the root module and every submodule |
| `make check-root-deps` / `make check-submodule-deps` | Verify exact module and package/test import graphs via `tools/check-deps.sh` |
| `make check-platforms` | Cross-compile production and test packages for 5 OS/arch targets via `tools/check-platforms.sh` (compile-only) |
| `make bench` / `make bench-guard` | Run **root-module** benchmarks (`-benchmem`; nested Go modules are excluded) / guard `0 B/op`, `0 allocs/op` on normalized hot paths |
| `make lint` | Run Makefile-pinned `golangci-lint` across all discovered Go modules using [`.golangci.yml`](../.golangci.yml) |
| `make fmt-check` | Verify `gofmt` and `golangci-lint fmt` across all tracked and unignored Go files |
| `make deps-check` | Verify module paths and exact root/submodule dependency graphs |
| `make purity-check` | Verify tracked Go sources contain zero host-application references |
| `make docs-check` | Validate local file links and heading anchors in repository Markdown via `tools/doc_links.py` |
| `make tidy` / `make tidy-check` | Run `go mod tidy` / read-only `go mod tidy -diff` across all discovered modules |
| `make test-tools` | Run isolated tooling and Makefile flag regression tests (`tools/tests/test_tools.py`) |
| `make tools-check` | Compile Python tools in memory, syntax-check `tools/*.sh`, and run `actionlint` |
| `make check` | Run `fmt-check`, `deps-check`, `purity-check`, `docs-check`, `tidy-check`, and `test-tools` |
| `make vulnerabilities` | Scan every module independently with pinned `govulncheck` |
| `make module-matrix` | Print module inventory and declared Go floors via `fastrelease modules` |
| `make fastrelease-check` | Read-only manifest check (`RELEASE_CHECK=1` for strict, `PUBLISHED=1` for local tags) |
| `make fastrelease-plan` / `make fastrelease-status` | Preview staged release batches and tag/commit status via `fastrelease` |
| `make fastrelease-prefetch` / `make fastrelease-candidate` | Warm external caches (with optional authenticated evidence) and run offline SDK candidate checks |
| `make fastrelease-verify` | Verify published tags via public Go proxy, SumDB, and direct Git provenance |
| `make api-check` | Release compatibility gate with an explicit published base. Local default `BASE=none` skips it |
| `make release-check` | Frozen per-target gate: SHA, explicit API baseline, strict manifest check and independent consumer |

Use `MODULES=". automem/sysprobe geo objstore/bbolt objstore/etcd observe/otel"` (or a single module directory) with `lint`,
`tidy`, or `tidy-check` to narrow execution. Pass `GO=/absolute/path/to/go` to
exercise a specific installed Go toolchain (for example Go `1.25.0`; modules declaring
a higher Go floor (currently all five optional adapters at Go `1.26.0`) are skipped on
older toolchains).

By default the optional modules are vetted, tested and linted against root source
without changing tracked files. After updating an adapter to a published root, set
`FASTKIT_ROOT_MODE=pinned` for an additional test with its real dependency pin.
Explicit pinned mode also applies to tidy and tidy-check; it never falls
back to local source. The local source-mode fallback
for a pending root pin with neither an archive checksum nor a local tag is not release evidence.
The new `observe/otel` module deliberately pins the pending root v0.4.0; no published
root checksum exists yet. Source qualification uses the temporary candidate-root binding.
Run the pinned gate and independent consumer verification after the root is published.

## Dependency and platform scripts

- `tools/check-deps.sh`: POSIX shell script (no Python dependency) so native CI
  jobs on Linux, macOS, and Windows verify exact module and test-package import
  closures directly.
- `tools/check-platforms.sh`: Cross-compiles both production and test packages
  for `linux/amd64`, `linux/arm64`, `darwin/arm64`, `windows/amd64`, and
  `windows/arm64` (`CROSS_TARGETS` overrides). Compiles supported adapters
  against the candidate root using an ephemeral alternate modfile without
  mutating checked-in pins.
- `tools/doc_links.py`: Checks local file paths and GitHub-style heading anchors
  in tracked and unignored Markdown files, skipping fenced/inline code and
  external URLs.
- `tools/fk.py`: Multi-module runner (`modules`), repo hygiene checks (`repo`),
  hot-path zero-allocation guard (`bench-guard`), and pinned `govulncheck`
  runner (`vuln`).

## Read-only release gates via `fastrelease`

[release-policy.json](release-policy.json) declares the committed SDK roles
(`.`: zero external dependencies; `automem/sysprobe`: Go `1.26.0+`, depends on `.` and pinned
`golang.org/x/sys`; `geo`: Go `1.26.0+`, depends on `.` and pinned
`github.com/gaissmai/bart`; `objstore/bbolt`: Go `1.26.0+`, depends on `.` and pinned
`go.etcd.io/bbolt`; `objstore/etcd`: Go `1.26.0+`, depends on `.` and pinned
`go.etcd.io/etcd/client/v3`; `observe/otel`: Go `1.26.0+`, depends on `.` and the OTel SDK and OTLP/HTTP exporters) and committed consumer fixtures under `tools/testdata/`.
The Geo fixture imports only `geo`, so its only direct consumer requirement is the Geo module.
Geo itself requires the root SDK; this library dependency is distinct from the external consumer’s direct imports.
Use this single repository policy for new releases; historical policy snapshots remain in their immutable Git tags.

FastKit uses **staged** releases (root SDK first, optional submodules
independently after the root tag is reachable); it does **not** set `same_commit`
or use `prepare-checksums`, and has no tag-triggered binary release workflow.

GitHub Actions installs verified `fastrelease v0.1.5` via its commit-pinned
composite action with an independently pinned Linux `amd64` archive SHA-256:

- **module discovery**: enumerate each committed SDK and its exact `go.mod` floor.
- **toolchain-free gates**: check manifests, plans and status without publishing.
- **per-SDK jobs**: compare the last real stable module tag with the current SHA
  using FastRelease API check and the project toolchain (synthetic next minor).
  Then prefetch authenticated evidence for this SDK and run its independent
  consumer offline on its own Go floor. Root also runs with no external
  evidence. Only the reviewed, first `observe/otel` adapter at the root stage
  gets a source-only floor job. The adapter stage requires actual pinned sums
  and consumer success, never a fallback on a failed download.

`make api-check` remains a diagnostic; its default `BASE=none` prints
**skipped**. `make release-check` cannot skip a historical comparison. Fetch
full tags, confirm their remote identities and select exactly one SDK in a
clean checkout. A first adapter needs explicit `BASE=first` and no existing
module tags. A strict check always verifies manifests and independent consumers.
See the release guide for using real optional dependencies.

```sh
make api-check BASE=v0.3.7 API_VERSION=v0.4.0 API_TARGET=. API_PREFETCH=1
make release-check RELEASE_SHA="$(git rev-parse HEAD)" BASE=v0.3.7 \
  FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.4.0 GO="$GO125" API_GO="$PROJECT_GO"
```

A breaking change fails the patch gate. FastRelease reads committed source.
Run source tests and check the published pins separately. The benchmark
guard checks all eleven named scenarios, including Unicode and misses. Each
sample must meet its allocation budget. The encrypted benchmark formerly
named `BenchmarkEncryptedPutGetListRekey` is now `BenchmarkEncryptedPutGetList`
and measures Put, Get and List100 only.

See [release qualification](../docs/releasing.md) for the complete release procedure.

## Lint configuration

Enabled linters and formatters live in [`.golangci.yml`](../.golangci.yml); the
pinned `golangci-lint` version is defined in [`Makefile`](../Makefile) and
installed as a SHA-256-verified prebuilt binary in CI. Override `GOLANGCI_LINT`
with a compatible local binary when desired.
