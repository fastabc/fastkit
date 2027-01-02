# FastKit changelog

## v0.5.0

This minor release adds root SDK APIs while keeping the Go floor and module boundaries unchanged.

- **Root SDK** (Go 1.25.0; no external requirements): `buildinfo.CollectComponents` and `FormatShortVersion` expose build diagnostics; `cryptox.OpenOrInitFileKeyRing` supports explicit initial provisioning; `daemon.ReadCredentialOrEnv` selects a protected credential file or an explicitly named environment variable. Credential-file failure does not silently fall back to the environment.
- **WAL and object stores**: reject sequence exhaustion before writing; keep segment metadata consistent after partial deletion. In `SyncAlways` mode, rollback syncs the truncated segment or removed segment’s directory. If rollback cannot establish a durable state, reject further mutations until the log or file store is reopened. File, bbolt and etcd now validate frame lengths without integer overflow on 32-bit targets.
- **Key material and process diagnostics**: reject an empty file-keyring directory rather than using the working directory, and prevent a read begun before cache invalidation from filling the new cache with stale keys. Build diagnostics handle Go pseudo-versions and tab-separated module requirements. Memory probes preserve zero readings and saturate separately sampled cgroup counters instead of reporting full usage.
- **Geo and network helpers**: canceled Geo refreshes no longer wait behind another refresh. Ordinary updater errors do not print a signed source URL and still support `errors.Is` / `errors.As`. Prefix coalescing normalizes a single prefix; connection unwrapping no longer requires comparable connection values.
- **Module versions**: root `v0.5.0`; optional SDKs `automem/sysprobe/v0.5.0`, `geo/v0.5.0`, `objstore/bbolt/v0.5.0`, `objstore/etcd/v0.5.0` and `observe/otel/v0.5.0`. All five retain Go 1.26.0 and are versioned independently after the root.

## v0.4.0

- **Root SDK** (Go 1.25.0, no external requirements): introduce `observe` (bounded pure metric registry), `observe/prom` (Prometheus exposition), `observe/trace` (W3C propagation), and `systemd` / `systemd/daemon` (explicit unit, independent managed directories, readiness/watchdog). Add `jsonx.StrictObject` for common strict object decoding; retain established root API signatures.
- **Correctness and durability**: reserve persistent file lease IDs across reopen, preserve FKS1 snapshots and WAL v1 complete-prefix recovery, document visibility vs durability and allow read-only replay callbacks to inspect state. Synchronize newly created parent directories for atomic filesystem writes. Publish coherent memory snapshots and bound duplicate coalescing reasons; distinguish exceptional singleflight exits.
- **HTTP and rules**: honor explicit identity/gzip exclusions and wildcard negotiation for SPA representations; strict Clash parsing recognizes top-level sections rather than importing metadata as rules.
- **Optional modules** (Go 1.26.0): publish `geo/v0.4.0` (public-remote location/ASN helper and validator/active snapshot consistency), `objstore/etcd/v0.4.0` (explicit borrowed-client construction and bounded fixed-revision reads), and first `observe/otel/v0.4.0` (OTLP/HTTP, explicit source/trace domains and shutdown). Each qualifies separately after the actual root tag. OTel pins `golang.org/x/net v0.64.0` to pick up dependency security fixes. The independently qualified `objstore/bbolt/v0.4.0` and `automem/sysprobe/v0.4.0` additionally pin the verified root, with no adapter implementation or third-party dependency changes.
- **Upgrade boundary**: quiesce old file-store writers and invalidate outstanding legacy lease handles before upgrading, restoring, or downgrading; old snapshots cannot reconstruct retired IDs. WAL v1 retains complete-record prefix recovery, not crash-atomic multi-frame batches. New Observe/systemd packages are first-release APIs, with no draft-name shims. Published modules keep their own immutable tags and checksums.

## v0.3.7

- **Root**: stays on Go 1.25.0 with zero external requirements. The Geo package is a separate module: upgrading the root does not pull in its prefix-table dependency.
- **New optional `geo` SDK** (Go 1.26.0): read GeoIP/GeoSite DAT and MMDB, query domain/IP matches, load selected CIDR groups without building lookup tables, opt into membership-only lookups without a global country index, and reload local databases. This first tag establishes Geo’s public API baseline. Reject malformed or unsupported DAT entries, preserve regex semantics, bound MMDB metadata and file reads, and retain the last good snapshot across failed or canceled updates; recognize atomic replacements with unchanged size and timestamps on Windows.
- **Optional `objstore/bbolt`**: publish ordered object batches, honor exclusive `WatchFrom`, release canceled registrations and evaluate read-only assertions in one transaction. Track lease expiry conservatively to avoid an unconditional full scan per write. The last driver tag was v0.3.5; its schema is unchanged.
- **Optional `automem/sysprobe` and `objstore/etcd`**: publish v0.3.7 with the verified root v0.3.7 pin and checksums. No adapter implementation change; `golang.org/x/sys` v0.51.0 and etcd API/client v3.7.5 remain the selected stable dependencies. All four optional modules retain Go 1.26.0.

## v0.3.6 (root tag only)

### Root SDK

- Keep file read-only snapshots fixed across object lease expiry. Live read-only wrappers still observe the underlying store. Writable recovery retains the existing TTL reconstruction rules.
- Bound scratch space for small limits over wide memory and file queries. File checkpoints now order owned snapshot data after releasing the engine and writer locks. WAL rotation and the cut remain serialized.
- Read bounded Linux memory samples through short reads and reject incomplete counters. The optional system probe uses these root readers.
- Make concurrent `TwoPhase.Close` calls wait on outstanding retirements without creating a waiter goroutine per call. A later prepare callback cannot block retirement completion; synchronous canceled drains return the context error. Reuse only the current pointer. Construct a new instance to roll back.
- Preserve `UpdateJSON` lease detachment, public method sets, Go 1.25.0, zero external requirements, and the v0.3.5 storage formats.

See [release qualification](docs/releasing.md) for the staged checks and [published versions](https://github.com/fastabc/fastkit/releases) for earlier releases.
