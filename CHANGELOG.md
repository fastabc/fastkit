# FastKit changelog

## v0.3.6 (unreleased)

### Root SDK

- Keep file read-only snapshots fixed across object lease expiry. Live read-only wrappers still observe the underlying store. Writable recovery retains the existing TTL reconstruction rules.
- Bound scratch space for small limits over wide memory and file queries. File checkpoints now order owned snapshot data after releasing the engine and writer locks. WAL rotation and the cut remain serialized.
- Read bounded Linux memory samples through short reads and reject incomplete counters. The optional system probe uses these root readers.
- Make concurrent `TwoPhase.Close` calls wait on outstanding retirements without creating a waiter goroutine per call. Reuse only the current pointer. Construct a new instance to roll back.
- Preserve `UpdateJSON` lease detachment, public method sets, Go 1.25.0, zero external requirements, and the v0.3.5 storage formats.

### Optional bbolt driver (separate candidate)

- Publish committed object batches in order, enforce the exclusive `WatchFrom` lower bound, and release cancellation registrations on slow-reader eviction and close. Overflow requires a new view.
- Evaluate read-only assertions in a single read transaction. Avoid scanning all live leases on every write using a conservative in-memory expiry hint. Rebuild the hint on reopen.
- Keep Go 1.26.0, bbolt v1.5.1, and the existing schema. Upgrading only the root does not upgrade this driver.

See [release qualification](docs/releasing.md) for the staged checks and [published versions](https://github.com/fastabc/fastkit/releases) for earlier releases.
