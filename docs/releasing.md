# FastKit release qualification

[简体中文](releasing.zh.md) · [Tooling](../tools/README.md) · [Module policy and consumer fixtures](../tools/release-policy.json)

FastKit publishes Go SDK modules, not a CLI, container or binary archive. This is the **two-stage v0.3.5 release plan** for the root SDK and all three optional modules (root baseline: published v0.3.3). The shared version does not mean all four tags use the same commit. A source test or an offline candidate is not a published module. Tags, not source constants, identify releases.

## Candidate notes and upgrade order

| Order | Proposed tag | Minimum Go | What changes for consumers |
| --- | --- | --- | --- |
| 1 | `v0.3.5` | 1.25.0 | The root still has no external requirements. `objstore.ErrNotFenced` and `IsNotFenced` become `ErrFenceRejected` and `IsFenceRejected` **without aliases**. A fence rejection still matches `ErrConflict`; do not retry it as an ordinary revision conflict. |
| 2 | `automem/sysprobe/v0.3.5` | 1.26.0 | `golang.org/x/sys` moves from v0.45.0 to v0.51.0, raising this optional probe's minimum Go from 1.25.0. Root-only consumers are unaffected. |
| 2 | `objstore/bbolt/v0.3.5` | 1.26.0 | First proposed tag of the independent, embedded B+Tree backend. Uses bbolt v1.5.1 and indirect x/sys v0.51.0. No bbolt dependency is added to the root or etcd module. |
| 2 | `objstore/etcd/v0.3.5` | 1.26.0 | etcd API, client and client/pkg move from v3.7.4 to v3.7.5. **Do not reuse** `objstore/etcd/v0.3.4`: it already identifies commit `79cd3c9`, with the earlier lease-renewal fix. |

The old etcd adapter at v0.3.4 calls `objstore.IsNotFenced`; a build selecting that adapter and **root** v0.3.5 will fail. Existing etcd consumers should keep the previous pair until the new adapter is verified, then upgrade root and adapter together. Direct callers must rename both fencing symbols.

Check the FastMesh management integration module and the FastGate CLI module in particular: both pin the old etcd adapter. FastGate also pins a pre-release bbolt pseudo-version; move it to the verified first bbolt tag in the same downstream change. Preparing FastKit does not update either repository.

## Before the root tag

1. Review and freeze both READMEs, these release notes, module manifests and checksums. Retain the **real published root pin v0.3.3** in optional manifests for now. No candidate root checksum, local `replace` or hand-edited hash belongs in Git.
2. Run native vet and race tests on **Go 1.25.0 for the root** and **Go 1.26.0 for the optional modules**. Use the repository toolchain for the full suite. Provide an isolated `etcd` executable on PATH for integration coverage; tests skipped for missing prerequisites are not passes. Check affected FastIAM/FastCert consumers against the source candidate when applicable.
3. On the exact signed candidate commit, qualify an independent root consumer. FastRelease reads **committed** files, not unstaged changes. Example commands from the repository root (use the indicated Go binaries):

```sh
make GO=/path/to/go1.25.0 GOPROXY=off test-root check-platforms
make GO=/path/to/go1.26.0 GOPROXY=off test-submodules
make GO=/path/to/go1.25.0 GOPROXY=off release-check FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.5 RELEASE_CHECK=1
make fastrelease-plan FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.5

# With the project Go toolchain and a warmed external dependency cache:
make GOPROXY=off test-all check-platforms
make check lint tools-check bench-guard vulnerabilities
```

The [CI workflow](../.github/workflows/ci.yml) validates; it does not publish. Native CI runs on Linux/macOS/Windows. The five cross-target builds are compile-only. `BASE=none` skips the historical API comparison; do not report it as a compatibility pass. By default, optional vet/test/lint exercise the current root source without modifying tracked pins. Tidy checks the actual published pins in this batch. An unpublished pin without a checksum may fall back to local source; that is not release evidence.

## Publish only when authorized

1. Check remote tags for collisions, push the signed candidate, and wait for required CI on that exact SHA. Publish only the signed root tag in stage 1. Verify a fresh, ordinary consumer with `make fastrelease-verify GO=/path/to/go1.25.0 FASTRELEASE_TARGET=. VERSION=v0.3.5` before creating the root GitHub Release titled **v0.3.5 (SDK)**.
2. For each authorized optional module, pin the now-verified root v0.3.5 and tidy using its real published checksums. Keep this change inside the optional module; do not modify the frozen root docs for a submodule tag. For example, after repinning the etcd adapter, run `FASTKIT_ROOT_MODE=pinned GO=/path/to/go1.26.0 python3 -B tools/fk.py modules test objstore/etcd` to exercise the real pin without a local replacement. Qualify the exact submodule candidate with FastRelease at Go 1.26.0: scope `FASTRELEASE_TARGET` and `FASTRELEASE_VERSION` to the table row, run strict check and plan, prefetch authenticated external evidence, then use its SHA-256 for the offline candidate. Re-run CI on its exact signed commit.
3. Push the module's own signed directory-prefixed tag. Verify that tag over the network, for example `make fastrelease-verify GO=/path/to/go1.26.0 FASTRELEASE_TAG=objstore/etcd/v0.3.5`. Do not move an old tag or disable checksum verification. Optional modules do not require separate GitHub Releases unless requested. Record tag, peeled SHA, CI and actual consumer outcome per module; do not mark the whole cohort published on root verification alone.
