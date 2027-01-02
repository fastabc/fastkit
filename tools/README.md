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
| `make module-matrix` | Print the frozen GitHub SDK matrix and declared Go floors via `fastrelease modules` |
| `make fastrelease-check` | Read-only manifest check (`RELEASE_CHECK=1` for strict staged mode, `PUBLISHED=1` for local tags) |
| `make fastrelease-plan` / `make fastrelease-status` | Preview staged release batches and tag/commit status via `fastrelease` |
| `make fastrelease-source` | Frozen-source independent consumer rehearsal; never publication evidence |
| `make fastrelease-staged` / `make release-tidy` | Explicit-version staged SDK consumer / frozen dependency hygiene against real predecessor tags |
| `make release-imports` / `make release-closure` | All-build-tag test/production internal-import boundaries / frozen root Linux package and module allowlists |
| `make release-docs` / `make release-notes` | Validate frozen links and version references / extract the exact changelog section |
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
Before publishing v0.5.0, keep the five adapters on their verified v0.4.0 root pins until the target root can be consumed. Do not write simulated checksums into tracked manifests. Use source qualification for development and the pinned gate plus independent consumer verification for releases.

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
or use `prepare-checksums`, and has no tag-triggered binary release workflow. For v0.5.0, `make fastrelease-plan FASTRELEASE_VERSION=v0.5.0` groups the six SDKs into batches of 1, 3 and 2.

GitHub Actions pins the FastRelease v0.2.1 action commit and Linux amd64 archive digest.
Each SDK row comes from the frozen official matrix. All six SDKs already have
published v0.4.0 baselines (including OTel); missing module tags fail closed.
The daily CI uses `qualify --source-mode --version auto` and separately tests
real pinned dependencies. This is not the formal staged gate. For a new
named release, `make release-check` requires a clean exact SHA, explicit module,
unused version and real module API base. It invokes the staged tidy and
independent consumer checks with authenticated upstream tags. Historical tags
are validated through published mode without a candidate ref.

The only approved cross-module internal import is from `observe/otel` to
`github.com/fastabc/fastkit/observe/internal/nilcheck`. Its four current
call sites are the imports in `observe/otel/{config,metrics,propagation,provider}.go`.
The root registry, Prometheus and OTel intentionally share typed-nil handling.
The exception does not allow other importers or other private packages.

Keep `make docs-check` locally to catch broken links in uncommitted and
untracked documents; the separate `release-docs` and `release-notes` use
only frozen files. Host-native import graph/race tests and compile-only
cross-platform checks supplement the frozen Linux root closure. FastKit
has no CLI assets, so no binary artifact policy applies. On trusted hosted Linux
push CI, `assert-tests` checks uncached run/pass for the real systemd PID1 smoke
and its default, custom and adopt cases; a skipped case does not qualify.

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
