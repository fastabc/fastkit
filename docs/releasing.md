# FastKit release qualification

[简体中文](releasing.zh.md) · [Tooling](../tools/README.md) · [Module policy](../tools/release-policy.json) · [Changes](../CHANGELOG.md)

FastKit ships Go SDKs, not a CLI or binary image. The [CI workflow](../.github/workflows/ci.yml) verifies commits and does not publish. The v0.3.7 release has five SDK targets, delivered in three stages with immutable tags:

| Module | Go floor | Target and baseline |
| --- | --- | --- |
| Root | 1.25.0 | `v0.3.7`, compare with immutable `v0.3.6`. Zero external requirements. |
| `geo` | 1.26.0 | First `geo/v0.3.7` tag; no historical public API to compare. |
| `objstore/bbolt` | 1.26.0 | `objstore/bbolt/v0.3.7`, compare with `objstore/bbolt/v0.3.5`; no v0.3.6 driver tag. |
| `automem/sysprobe`, `objstore/etcd` | 1.26.0 | Publish each at v0.3.7; API baselines are their respective v0.3.5 tags. |

The above table and commands document the completed v0.3.7 cohort. The new
`observe/otel` SDK is not included in that release. It requires the pending root
v0.3.8 with the new `observe` API; no root tag or checksum is assumed. Source-mode
qualification validates the development graph using a temporary modfile/workspace.
For a future release, verify the root first, fix the adapter to the actual published
root and both checksums, run pinned vet/race/tidy, then strictly qualify the
independent `observe/otel` consumer against its exact Go floor. Its first verified
tag establishes its baseline. Never count a development replacement or skipped API
comparison as published evidence.

## Before freezing

Set `GO125` and `GO126` to the exact floor binaries. Put the project toolchain, etcd and FastRelease v0.1.5 on PATH. Review READMEs, changelog, policy, manifests and sums before tagging. Leave the optional modules’ published root pins unchanged until the new root is verified.

```sh
export GOWORK=off GOTOOLCHAIN=local
unset FASTKIT_ETCD_ENDPOINTS
make GO="$GO125" test-root
make GO="$GO126" test-submodules
FASTKIT_ROOT_MODE=pinned make GO="$GO126" test-submodules
make test-all check-platforms check tools-check lint bench-guard vulnerabilities
```

`make bench` only benchmarks the root. Use one host and Go version for the equivalent Geo-module comparison, identical file contents, filters, hit/miss and case mix. Keep build/load, steady-state query, and cold/warm prefix-cache measurements separate. Compare at least ten samples (`ns/op`, `B/op`, `allocs/op`) and report data and Go versions. Do not claim inter-module parity from the FastKit-only command below.

```sh
"$GO126" -C geo test -mod=readonly -run '^$' -bench . -benchmem -count=10 .
"$GO126" -C objstore/bbolt test -mod=readonly -run '^$' -bench 'Benchmark(LiveLeases|ConcurrentPut|WatchHub)$' -benchmem -count=10 .
```

## 1. Root SDK

FastRelease reads the committed source. Verify a clean signed commit, unused remote tag, exact-SHA CI and independent consumer evidence. `BASE=none` skips comparison; it is not a passing API check.

```sh
make api-check BASE=v0.3.6 API_VERSION=v0.3.7 API_TARGET=. API_PREFETCH=1
make fastrelease-plan fastrelease-status FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.7
GOPROXY=off make GO="$GO125" release-check FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.7 RELEASE_CHECK=1
```

After pushing the authorized **signed** root tag, run `make GO="$GO125" fastrelease-verify FASTRELEASE_TARGET=. VERSION=v0.3.7`. Check the peeled SHA, public proxy/SumDB evidence and direct-origin checksums. Never move v0.3.6 or an existing tag; do not disable checksums to work around proxy delay.

## 2. Optional SDKs: Geo/bbolt, then sysprobe/etcd

Only after root verification, pin each not-yet-published optional module to the published root v0.3.7 and record its real checksums. Freeze a new signed commit per batch and check CI for that SHA: Geo/bbolt first, then sysprobe/etcd. Do not retag any previously published module. The source-mode test and local replacements do not qualify published pins. Geo’s first release establishes the baseline: require strict policy, compile/race, and the independent consumer fixture's matching and nonmatching GeoIP/GeoSite queries. Do not invent an older Geo version or count a skipped comparison. Use the project Go to compare bbolt, sysprobe and etcd historical APIs, and the exact module floor for independent candidates:

```sh
for sdk in objstore/bbolt automem/sysprobe objstore/etcd; do
    make api-check BASE=v0.3.5 API_VERSION=v0.3.7 API_TARGET="$sdk" API_PREFETCH=1 || exit 1
done
export GO="$GO126" FASTKIT_ROOT_MODE=pinned FASTRELEASE_VERSION=v0.3.7
make test-submodules
evidence_dir="$(mktemp -d)"
for sdk in geo objstore/bbolt automem/sysprobe objstore/etcd; do
    export FASTRELEASE_TARGET="$sdk" FASTRELEASE_EVIDENCE="$evidence_dir/${sdk##*/}.json"
    make fastrelease-plan fastrelease-status
    receipt="$evidence_dir/${sdk##*/}.receipt.json"
    make -s fastrelease-prefetch > "$receipt" || exit 1
    FASTRELEASE_EVIDENCE_SHA256="$(jq -er '.evidence_sha256' "$receipt")" || exit 1
    export FASTRELEASE_EVIDENCE_SHA256
    GOPROXY=off make release-check RELEASE_CHECK=1 || exit 1
done
```

After independently pushing each authorized signed module tag, verify each real consumer. Because staged tags resolve to different commits, FastRelease v0.1.5 published verification cannot reuse candidate supplemental evidence bound to a same-commit closure; normal published verification still authenticates the public proxy, SumDB, direct origin, committed checksums and the independent consumer:

```sh
for sdk in geo objstore/bbolt automem/sysprobe objstore/etcd; do
    unset FASTRELEASE_EVIDENCE FASTRELEASE_EVIDENCE_SHA256
    make GO="$GO126" fastrelease-verify FASTRELEASE_TAG="$sdk/v0.3.7" || exit 1
done
```

Keep the tag, peeled SHA, CI, evidence digest and consumer result per module. Only claim the modules actually verified in the **v0.3.7** GitHub Release (no SDK suffix). There are no CLI assets. Existing standalone adapter tags and Releases remain immutable.
