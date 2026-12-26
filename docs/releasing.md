# FastKit v0.2.0 release qualification

[简体中文](releasing.zh.md)

The source module, the optional platform probe and consumer projects have independent version boundaries. The current root release is `v0.2.0` (Git tag, **not a tracked version constant**). Local preparation and passing tests do not create new tags or releases in a remote registry.

| Module | Minimum Go | Dependency contract |
| --- | --- | --- |
| `github.com/fastabc/fastkit` | 1.25.0 | standard library and its own packages only |
| `github.com/fastabc/fastkit/automem/sysprobe` | 1.25.0 | FastKit root and pinned `golang.org/x/sys`; independently opted into with `sysprobe.Enable()` |
| `github.com/fastabc/fastkit/objstore/etcd` | 1.26.0 | FastKit root (`v0.3.0+`) and pinned `go.etcd.io/etcd/client/v3`; optional HA etcd backend (forbids SQLite/bbolt) |

The checked-in sysprobe manifest pins the reachable root release (`v0.2.0`), while the new `objstore/etcd` manifest targets the upcoming root release (`v0.3.0`, without any `replace` directive) because it depends on `objstore` and `cryptox` keyring APIs introduced after `v0.2.0`. For staged releases, publish and verify the root tag first; once the new root release is reachable, update and verify each optional module's actual checksums and publish its directory-prefixed tag (for example, `automem/sysprobe/v0.3.0` or `objstore/etcd/v0.3.0`). FastKit uses staged releases (no `same_commit` policy and no `prepare-checksums` step). No other project is automatically updated.

## Local gates

Run `test-all` and `check-platforms` with both the minimum Go 1.25.0 and the normal project toolchain (Go 1.27.5); run `release-check` / `fastrelease-candidate` with exact minimum Go 1.25.0, and `api-check` / `lint` / `vulnerabilities` with Go 1.27.5 (see [tools/README.md](../tools/README.md) for the full Make target list):

```sh
# With Go 1.25.0 (exact minimum toolchain required by fastrelease candidate):
make GOPROXY=off GO=/path/to/go1.25.0 test-all release-check check-platforms

# With the project toolchain (Go 1.27.5):
make GOPROXY=off test-all check-platforms
make check lint bench-guard
make api-check API_PREFETCH=1
make vulnerabilities
```

- `test-all` performs native vet/race tests for each module. Module and package/test import graphs are checked by `tools/check-deps.sh` with exact dependency boundaries; failures in `go list` cannot pass the checks.
- `check-platforms` uses `tools/check-platforms.sh` in a temporary directory to compile production and test packages for Linux amd64/arm64, macOS arm64, Windows amd64/arm64. Override `CROSS_TARGETS` for extra architectures. The optional probe is cross-compiled against the candidate root via a temporary alternate modfile, while checked-in pins remain unchanged. This is **compile-only** on non-host targets; ACLs, locking, nonblocking I/O and durability require native runtime tests. CI runs the 6-cell native race matrix (Linux/macOS/Windows × Go 1.25.0/1.27.5) separately from the 5-target `platforms` compile-only job; require green CI for the exact revision before any independently approved release.
- `check` / `lint` / `tools-check` / `bench-guard` / `vulnerabilities` verify formatting (`gofmt` + `golangci-lint fmt`), exact dependency graphs, local Markdown links and heading anchors (`tools/doc_links.py`), read-only `go mod tidy -diff`, tooling regression tests (`tools/tests/test_tools.py`), pinned `golangci-lint` (`.golangci.yml`), `actionlint`, zero-allocation hot-path benchmarks (`domainmatch`, `ruleset`, `netx`), and pinned `govulncheck` across every module.
- `release-check` / `fastrelease-*` runs read-only release gates with `fastrelease v0.1.5` against committed `HEAD` using [tools/release-policy.json](../tools/release-policy.json) and the consumer fixtures under `tools/testdata/`. `fastrelease check` verifies Go baselines, expected dependency contracts, version syntax, and the absence of development overrides or placeholder/test versions; `fastrelease candidate` packages frozen module archives into a strict read-only local file proxy with a fresh module cache, checksum verification, and public API/sysprobe consumer tests (no `replace` directives).
- Offline rehearsal uses cached external module downloads (`golang.org/x/sys`); run `make fastrelease-prefetch` once with network access if the local Go module cache is empty. To authenticate supplemental external checksums for an isolated consumer graph without editing tracked `go.sum` files, pass a private `FASTRELEASE_EVIDENCE` file to `make fastrelease-prefetch`, verify its reported `evidence_sha256`, and pass both to offline `make fastrelease-candidate`. Synthetic candidate versions cannot exist in the public checksum DB, so `fastrelease` isolates only the local candidate module path without editing global Go settings. No external proxy, real tag, upload, or consumer repository mutation is performed during `candidate`.
- `api-check` delegates to `fastrelease api-check` (requires Go 1.26+ for pinned `apidiff`) with offline same-repository resolution and concurrent module checking. Against `BASE=v0.2.0`, [tools/release-policy.v0.2.0.json](../tools/release-policy.v0.2.0.json) supplies the historical `scripts/testdata/` fixture paths and `API_TARGET` defaults to `.` until a newer root tag with `tools/testdata/` becomes `BASE` (and `automem/sysprobe` is tagged). Pass `API_PREFETCH=1` on a cold cache, `API_VERSION=next-patch` for patch checks, or `API_SKIP_PIN_ONLY=1` for fast local iteration.
- CI installs verified `fastrelease v0.1.5` through the FastRelease composite Action pinned to a full commit SHA with an independently pinned Linux `amd64` archive SHA-256, and splits verification into parallel jobs: `modules` (dynamic SDK Go-floor discovery), toolchain-free `release-gates` (`check`, selective/full `plan`, `status`), `native` (6-cell race matrix + `bench-guard`), `platforms` (5-target cross-compile), `fastrelease` (strict zero-evidence offline root candidate + evidence-authenticated offline matching SDK candidate per discovered SDK Go floor), `api-check`, `vulnerabilities`, and `lint` (SHA-256-verified prebuilt `golangci-lint`, `check`, and `actionlint`). Local shortcuts are `make module-matrix`, `make fastrelease-check`, `make fastrelease-plan`, `make fastrelease-status`, `make fastrelease-prefetch`, `make fastrelease-candidate`, `make fastrelease-verify`, and `make api-check`. Actual tagging, publication and native platform probe tests remain in this repository.

## Subsequently publishing an approved version

1. Review the complete candidate diff, confirm the dependency graphs, native tests, compile-only targets, lint/API/vulnerability checks, and local archive rehearsal. Ensure there are no `replace`, `exclude`, placeholder or test-version entries in a release manifest. The local rehearsal is evidence of source packaging and consumption, not published version availability.
2. After separate explicit authorization, verify the root version is unused, push the approved signed revision, require successful CI for that exact commit, then create and push its signed immutable version tag, and validate a fresh, ordinary external consumer that uses the actual root tag and normal checksum policy (`make fastrelease-verify VERSION=vX.Y.Z FASTRELEASE_TARGET=.`). No local replacement.
3. If desired, pin the optional probe to that reachable root, reverify its actual versioned module independently, publish its own nested-module tag, and verify it with `make fastrelease-verify FASTRELEASE_TAG=automem/sysprobe/vX.Y.Z`. Only then update downstream consumers as separately requested.

The CI workflow is validation-only on main/master changes and pull requests. It has no tag-triggered publication, write permissions or release step.
