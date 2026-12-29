# FastKit changelog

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
