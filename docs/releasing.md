# FastKit v0.2.0 release qualification

[简体中文](releasing.zh.md)

The source module, the optional platform probe and consumer projects have independent version boundaries. The planned root version is `v0.2.0` (Git tag, **not a tracked version constant**). Local preparation and passing tests do not create that version in a remote registry.

| Module | Minimum Go | Dependency contract |
| --- | --- | --- |
| `github.com/fastabc/fastkit` | 1.25.0 | standard library and its own packages only |
| `github.com/fastabc/fastkit/automem/sysprobe` | 1.25.0 | FastKit root and pinned `golang.org/x/sys`; independently opted into with `sysprobe.Enable()` |

The existing checked-in sysprobe manifest may still pin the already published root version. Do not replace this pin with an unpublished version just to prepare the root release. If publishing a matching sysprobe version is desired, first make the root release reachable, then update and verify the optional module's actual dependency version and publish a directory-prefixed tag, `automem/sysprobe/v0.2.0`. No other project is automatically updated.

## Local gates

Run using the minimum installed Go 1.25.0 and repeat with the normal project toolchain:

```sh
# GO=/absolute/path/to/go is optional; GOWORK is disabled in these gates.
make GOPROXY=off test-all release-check
make GOPROXY=off check-platforms
```

- `test-all` performs native vet/race tests for each module. Module and package/test import graphs have exact dependency boundaries; failures in `go list` cannot pass the checks. `check-release-manifests` checks the Go baseline, expected requirements, version syntax, absence of development overrides and placeholder/test versions.
- `check-platforms` uses a temporary directory and compiles production and test packages for Linux amd64/arm64, macOS arm64, Windows amd64/arm64. Override `CROSS_TARGETS` for extra architectures. The optional probe is cross-compiled against the candidate root via a temporary alternate modfile, while checked-in pins remain unchanged. This is **compile-only** on non-host targets; ACLs, locking, nonblocking I/O and durability require native runtime tests. CI is configured to run native race tests on Linux/macOS/Windows at the supported toolchains; require green CI for the exact revision before any independently approved release.
- `release-check` / `test-release-dryrun` constructs temporary Go module archives from the candidate source, including tracked files and non-ignored untracked files from the working tree (not ignored local caches), with a content-derived `v0.2.0-testrelease.g...` version. A temporary sysprobe manifest alone is pinned to that synthetic root. The script builds separate consumer modules with fresh module cache via a local file proxy, no replace directive, checksum verification, actual tests of the public API and explicit sysprobe registration. The root consumer must have no external modules; the optional consumer may additionally use sysprobe and its pinned `x/sys`. Python 3 is used only to package the temporary archives; it is not a library dependency.
- Offline rehearsal uses the cached `x/sys` module ZIP, metadata and tracked SHA-256 module checksums; ensure that dependency is already cached. Synthetic private module versions cannot exist in the public checksum DB; only that local test namespace is exempted, without editing global Go settings. No external proxy, real tag, upload, or consumer repository mutation is used.

## Subsequently publishing an approved version

1. Review the complete candidate diff, confirm the dependency graphs, native tests, compile-only targets and local archive rehearsal. Ensure there are no `replace`, `exclude`, placeholder or test-version entries in a release manifest. The local rehearsal is evidence of source packaging and consumption, not published version availability.
2. After separate explicit authorization, verify the root version is unused, push the approved signed revision, require successful CI for that exact commit, then create and push its signed immutable version tag, and validate a fresh, ordinary external consumer that uses the actual root tag and normal checksum policy. No local replacement.
3. If desired, pin the optional probe to that reachable root, reverify its actual versioned module independently, and publish its own nested-module tag. Only then update downstream consumers as separately requested.

The CI workflow is validation-only on main/master changes and pull requests. It has no tag-triggered publication, write permissions or release step.
