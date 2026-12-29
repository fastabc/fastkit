# FastKit release qualification

[简体中文](releasing.zh.md) · [Tooling](../tools/README.md) · [Module policy](../tools/release-policy.json) · [Candidate notes](../CHANGELOG.md)

The root SDK candidate is **v0.3.6**, based on published v0.3.5. FastKit ships Go modules only. There is no CLI, image or binary release. Each tag requires separate authorization. The [CI workflow](../.github/workflows/ci.yml) validates commits and creates no Release.

| Module | Go floor | Delivery |
| --- | --- | --- |
| Root | 1.25.0 | Qualify `v0.3.6` first. No external requirements or storage migration. |
| `objstore/bbolt` | 1.26.0 | Qualify `objstore/bbolt/v0.3.6` separately after the root is available. This tag carries the ordering and read-only fixes. |
| `automem/sysprobe` | 1.26.0 | Keep v0.3.5. Select the new root for sampling fixes. Linux coverage is extended. |
| `objstore/etcd` | 1.26.0 | Keep v0.3.5. The driver retains server-side revision and expiry semantics. |

Before v0.3.5 the fencing names were `ErrNotFenced` and `IsNotFenced`. Use `ErrFenceRejected` and `IsFenceRejected` with root v0.3.5 or newer. Never retry a fence rejection as an ordinary conflict. The old etcd adapter v0.3.4 requires the old symbols.

## Before freezing the root

Review both READMEs, the changelog, these notes, policy, manifests and checksums together. Leave all three optional modules pinned to the published root v0.3.5. Use the exact floor binaries in GO125 and GO126 and the project toolchain on PATH. Provide a local etcd executable. Require native Linux, macOS and Windows CI on the signed candidate. Cross-builds compile production and test packages only.

```sh
export GOWORK=off GOTOOLCHAIN=local
unset FASTKIT_ETCD_ENDPOINTS
make GO="$GO125" test-root
make GO="$GO126" test-submodules
FASTKIT_ROOT_MODE=pinned make GO="$GO126" test-submodules
make test-all check-platforms check tools-check lint bench-guard bench
make vulnerabilities
```

For performance claims, compare at least ten like-for-like samples on the same host. `make bench` covers the root only; the bbolt benchmarks are in a nested module. Run them explicitly against its recorded root pin (repeat after the staged pin update):

```sh
"$GO126" -C objstore/bbolt test -mod=readonly -run '^$' -bench 'Benchmark(LiveLeases|ConcurrentPut|WatchHub)$' -benchmem -count=10 .
```

## Frozen root and publication

FastRelease v0.1.5 reads committed source. Use a clean signed candidate. Check the remote, tag availability, commit signature and CI for that exact SHA. A default `BASE=none` is a skip. The root requires no external candidate evidence. Warm the API comparison cache if necessary.

```sh
make api-check BASE=v0.3.5 API_VERSION=v0.3.6 API_TARGET=. API_PREFETCH=1
make fastrelease-plan fastrelease-status FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.6
GOPROXY=off make GO="$GO125" release-check FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.6 RELEASE_CHECK=1
# Only after publication of the authorized root tag
make GO="$GO125" fastrelease-verify FASTRELEASE_TARGET=. VERSION=v0.3.6
```

Check the peeled commit, public proxy, SumDB and direct-origin sums. Only after successful independent consumption and separate authorization create the root SDK Release with the title **v0.3.6**, without a suffix. Only CLI Releases use a `(CLI)` suffix; FastKit has none. Never move a tag. Source tests, preview status or offline qualification cannot establish publication.

## Optional driver

After root verification, update only the authorized adapter's root requirement and real checksums. Use the actual published archive. Keep the staged policy and avoid same-commit checksum preparation. A source-mode pass does not qualify the published adapter: test the new root pin with no workspace or local replacement. Freeze a new signed commit, check its exact CI and confirm the version remains unused. For bbolt, use the project toolchain for API comparison, then the exact optional Go floor for the remaining checks.

```sh
make api-check BASE=v0.3.5 API_TARGET=objstore/bbolt API_VERSION=v0.3.6 API_PREFETCH=1
export FASTKIT_ROOT_MODE=pinned GO="$GO126"
export FASTRELEASE_TARGET=objstore/bbolt FASTRELEASE_VERSION=v0.3.6
make test-submodules fastrelease-plan fastrelease-status
export FASTRELEASE_EVIDENCE="$(mktemp -d)/bbolt.json"
make fastrelease-prefetch
# Set FASTRELEASE_EVIDENCE_SHA256 from the trusted prefetch report.
: "${FASTRELEASE_EVIDENCE_SHA256:?trusted digest required}"
GOPROXY=off make release-check RELEASE_CHECK=1
# Only after the authorized driver tag is published
make fastrelease-verify FASTRELEASE_TAG=objstore/bbolt/v0.3.6
```

Preserve the prefetch digest, tag, peeled SHA, CI and actual consumer results per target. Treat an archive mismatch as a blocking error. Optional modules normally receive only their own prefixed tag. Downstream changes are separate.
