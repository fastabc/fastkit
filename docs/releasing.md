# FastKit release qualification

[简体中文](releasing.zh.md)

FastKit publishes Go SDK modules, not a binary or container. The proposed root candidate is `v0.3.3`, relative to the published `v0.3.2`. A candidate name, a passing local test or an archive rehearsal is not a release. Version identity comes from the immutable Git tag, not a source constant.

| Source module | Minimum Go | Dependency and release boundary |
| --- | --- | --- |
| `github.com/fastabc/fastkit` | 1.25.0 | Standard library and its own packages. Includes `tlsstore`; importing it does not require a CA, DNS driver or etcd client. |
| `…/automem/sysprobe` | 1.25.0 | Pins the released root (`v0.3.3` for this cohort) and `golang.org/x/sys`. Opt in with `sysprobe.Enable()`. |
| `…/objstore/etcd` | 1.26.0 | Pins the released root (`v0.3.3` for this cohort) and the etcd v3 client. Only consumers of this optional backend need etcd. |

## Candidate notes

- **Rooted filesystem writes:** `fsx.WriteFileAtomicAt` uses a single trusted pinned root and reports rename plus durability independently. Root tests cover renamed directories and injected directory sync failure.
- **Object store queries:** ordered `Range.Limit` and native key/version-only `KeysOnly`, including encrypted/file/memory and etcd; projected ranges are rejected for watches. Use normal `ListMeta` for full metadata.
- **Atomic leased mutations:** one `Apply` can bind new or existing object leases along with `CheckOnly` preconditions, without partial commit. Existing single-lease WAL records and new multi-lease records are covered by crash/replay tests.
- **Renewal:** live file-store renewal no longer waits behind unrelated disk writes; etcd unchanged-metadata named-lease renewal retains its MVCC revision. Native lease TTL observations have coarse-second precision; fail closed when the lease or revision cannot be verified.
- **Consumer qualification:** test FastIAM and FastCert against source candidate before publishing, and repeat real published module consumers afterwards.

## Qualify the source

Run these commands on the reviewed commit. FastRelease reads the committed source, so its output cannot qualify uncommitted fixes. See [tools/README.md](../tools/README.md) for prerequisites and [tools/release-policy.json](../tools/release-policy.json) for the module inventory and consumer fixtures.

```sh
# With the exact root minimum toolchain; the candidate must consume the root alone.
make GO=/path/to/go1.25.0 GOPROXY=off test-all check-platforms
make GO=/path/to/go1.25.0 GOPROXY=off release-check FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.3 RELEASE_CHECK=1

# With the project toolchain (Go 1.27.5).
make GOPROXY=off test-all check-platforms
make check lint tools-check bench-guard vulnerabilities
```

- **Development API policy:** Earlier-version compatibility is not a release requirement for FastKit v0.3.3. The repository selects `BASE=none`: record the historical API comparison as **not applicable**, never as passed. The current public interface must still compile and behave correctly for the independent source consumer. The FastRelease tool itself is unchanged.
- **Platform evidence:** Native vet/race tests run only for modules supported by the selected Go version. Go 1.25 cannot qualify the etcd module. To exercise its runtime integration, put an `etcd` executable on PATH. CI runs a 6-cell native matrix (Linux/macOS/Windows × Go 1.25.0/1.27.5); the five Linux/macOS/Windows targets in `check-platforms` are compile checks, not remote runtime tests. Temporary modfiles test optional packages against the working root without altering their published pins.
- **Packaging evidence:** `fastrelease check`, `plan` and `status` inspect the version and release topology. `candidate` exercises independent consumers with an isolated module cache and local proxy, without changing other repositories or creating a tag. Use the target's exact minimum Go. If external dependencies need prefetching, bind the supplemental evidence and its SHA-256 to the same candidate, target and toolchain before offline verification. This is not verification of a published tag.
- **CI:** The [workflow](../.github/workflows/ci.yml) pins FastRelease to a commit and verifies its archive checksum. Require its native, current-consumer, packaging, dependency, lint and vulnerability gates on the exact release revision; the workflow validates but does not publish.

## Publish only after authorization

1. Confirm the selected root version is unused, freeze the signed source commit, and require its gates above. Push that revision and, after exact-commit CI passes, create and push its signed root tag.
2. Verify the real published module from a fresh consumer with ordinary checksum verification and no local replacement: `make fastrelease-verify VERSION=vX.Y.Z FASTRELEASE_TARGET=.`.
3. Optional modules follow **later**, only when separately requested: pin the now-reachable root, record real checksums without `replace`, verify that module at its exact Go floor, publish its directory-prefixed tag and verify it, e.g. `make fastrelease-verify FASTRELEASE_TAG=objstore/etcd/vX.Y.Z`. The probe uses `automem/sysprobe/vX.Y.Z`. Root preparation does not update either manifest or any downstream repository. This staged policy does not require all tags to reference one commit.
