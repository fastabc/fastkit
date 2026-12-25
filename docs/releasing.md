# FastKit v0.2.0 release qualification

[简体中文](releasing.zh.md)

The source module, the optional platform probe and consumer projects have independent version boundaries. The current root release is `v0.2.0` (Git tag, **not a tracked version constant**). Local preparation and passing tests do not create new tags or releases in a remote registry.

| Module | Minimum Go | Dependency contract |
| --- | --- | --- |
| `github.com/fastabc/fastkit` | 1.25.0 | standard library and its own packages only |
| `github.com/fastabc/fastkit/automem/sysprobe` | 1.25.0 | FastKit root and pinned `golang.org/x/sys`; independently opted into with `sysprobe.Enable()` |

The checked-in sysprobe manifest pins the reachable root release (`v0.2.0`). For future releases, do not replace this pin with an unpublished version before the root tag is reachable; once a new root release is reachable, update and verify the optional module's actual dependency version and publish its directory-prefixed tag (for example, `automem/sysprobe/v0.2.0`). No other project is automatically updated.

## Local gates

Run using the minimum installed Go 1.25.0 and repeat with the normal project toolchain:

```sh
# GO=/absolute/path/to/go is optional; GOWORK is disabled in these gates.
make GOPROXY=off test-all release-check
make GOPROXY=off check-platforms
```

- `test-all` performs native vet/race tests for each module. Module and package/test import graphs are checked by `tools/check-deps.sh` with exact dependency boundaries; failures in `go list` cannot pass the checks.
- `check-platforms` uses `tools/check-platforms.sh` in a temporary directory to compile production and test packages for Linux amd64/arm64, macOS arm64, Windows amd64/arm64. Override `CROSS_TARGETS` for extra architectures. The optional probe is cross-compiled against the candidate root via a temporary alternate modfile, while checked-in pins remain unchanged. This is **compile-only** on non-host targets; ACLs, locking, nonblocking I/O and durability require native runtime tests. CI is configured to run native race tests on Linux/macOS/Windows at the supported toolchains; require green CI for the exact revision before any independently approved release.
- `release-check` / `fastrelease-*` runs read-only release gates with `fastrelease v0.1.3` against committed `HEAD` using [tools/release-policy.json](../tools/release-policy.json) and the consumer fixtures under `tools/testdata/`. `fastrelease check` verifies Go baselines, expected dependency contracts, version syntax, and the absence of development overrides or placeholder/test versions; `fastrelease candidate` packages frozen module archives into a strict read-only local file proxy with a fresh module cache, checksum verification, and public API/sysprobe consumer tests (no `replace` directives, no Python dependency).
- Offline rehearsal uses cached external module downloads (`golang.org/x/sys`); run `make fastrelease-prefetch` once with network access if the local Go module cache is empty. Synthetic candidate versions cannot exist in the public checksum DB, so `fastrelease` isolates only the local candidate module path without editing global Go settings. No external proxy, real tag, upload, or consumer repository mutation is performed during `candidate`.
- CI installs verified `fastrelease v0.1.3` through the FastRelease composite Action pinned to a full commit SHA, with an independently pinned archive SHA-256 checked against `SHA256SUMS` and the downloaded archive, and runs it for `check`, selective (`--target .`) and full `plan`, `prefetch`, and selective/full `candidate` alongside the native three-OS test matrix. Local shortcuts are `make fastrelease-check`, `make fastrelease-plan`, `make fastrelease-prefetch` and `make fastrelease-candidate` (requires Go 1.25.0). Actual tagging, publication and native platform probe tests remain in this repository.

## Subsequently publishing an approved version

1. Review the complete candidate diff, confirm the dependency graphs, native tests, compile-only targets and local archive rehearsal. Ensure there are no `replace`, `exclude`, placeholder or test-version entries in a release manifest. The local rehearsal is evidence of source packaging and consumption, not published version availability.
2. After separate explicit authorization, verify the root version is unused, push the approved signed revision, require successful CI for that exact commit, then create and push its signed immutable version tag, and validate a fresh, ordinary external consumer that uses the actual root tag and normal checksum policy. No local replacement.
3. If desired, pin the optional probe to that reachable root, reverify its actual versioned module independently, and publish its own nested-module tag. Only then update downstream consumers as separately requested.

The CI workflow is validation-only on main/master changes and pull requests. It has no tag-triggered publication, write permissions or release step.
