# FastKit

[中文文档](README.zh.md)

FastKit is a lightweight Go infrastructure library providing reusable primitives for domain and IP matching, durable filesystem operations, bounded I/O, concurrency control, lifecycle orchestration, memory governance, SSRF-safe networking, authenticated encryption, strict HTTP helpers, and embedded SPA serving.

## Design Guarantees

- **Zero external dependencies in the root module**: `github.com/fastabc/fastkit` targets Go `1.25.0` and uses the Go standard library exclusively — zero `require` entries (not even `golang.org/x/sys`).
- **Isolated optional submodule**: platform syscall probes that require `golang.org/x/sys` live in the standalone `automem/sysprobe` submodule and are enabled explicitly via `sysprobe.Enable()`.
- **Zero-allocation hot paths**: normalized lookups in `domainmatch`, `ruleset`, and `netx.TrustedProxyMatcher` perform `0 allocs/op`.
- **Explicit durability and fail-closed defaults**: atomic writes distinguish unsynced vs `SyncFile`/`SyncDir` guarantees, JSON/CORS/SSRF helpers reject unsafe or ambiguous inputs by default, and rule-set importers never conflate source and destination CIDRs.

## Requirements & Installation

- Go `1.25.0` or newer

```bash
go get github.com/fastabc/fastkit
```

Optional cross-platform memory probe submodule (needed only for `darwin`/`ios`/`bsd`/`windows` OS memory probes or Linux `sysinfo`/`statfs` fallbacks):

```bash
go get github.com/fastabc/fastkit/automem/sysprobe
```

## Packages

### Core Module (`github.com/fastabc/fastkit`)

| Package | Summary |
| --- | --- |
| `domainmatch` | GC `noscan` `FlatSuffixIndex`, build-time `SuffixMap[V]`, compact ASCII Aho-Corasick `ACMatcher`, checked `TryFreeze*` constructors, and RFC 6125 single-label wildcard matching / authority stripping (`StripAuthority`, `MatchWildcard*`, `ValidatePattern`). |
| `ruleset` | Immutable `HostSet`, merged-interval `IPSet` (preserving `<96`-bit IPv4-mapped IPv6 prefixes), and `Matcher` compilation with strict importers for canonical JSON, Clash line-oriented sets, and a sing-box JSON subset (binary `.mrs`/`.srs` decoding is excluded). |
| `fsx` | Atomic file writes with explicit `WriteOptions{Perm, SyncFile, SyncDir}` and `WriteResult{Renamed}`, two-step `StageFileAtomic`, cross-platform exclusive locking (`AcquireLock`, `AcquireDirLock`, `AcquireLockContext`; pure-stdlib Windows `LockFileEx`), and symlink-safe `Roots.OpenRoot` / `ReadFileWithin`. |
| `iox` | Bounded `ReadAllMax` reader and capacity-capped pools (`BufferPool`, `BytesPool`, 4-tier `TieredBytesPool`). |
| `syncx` | Jittered `Backoff` (`JitterHalf` / `JitterPlusHalf`, `ResetIfHealthy`), per-key `Coalescer` with `MaxLag`/`SwapHint`, context-aware `Gate`, generic `Singleflight[K, V]` with independent waiter cancellation, dynamic `TokenBucket`, and 250 ms `CoarseNowNano`. |
| `lifecycle` | `SignalContext`, idempotent phase-tracking `Shutdown`, two-phase atomic reload `TwoPhase[T]`, `PreparedChange`, and panic-safe `RunPeriodic`. |
| `automem` | Pure-stdlib Linux cgroup v1/v2 & `/proc` memory quota detection, `GOMEMLIMIT`/`GOGC` `AutoTune`, `ByteBudget`, lock-free pressure `Gate`, `Semaphore`, three-tier watermark `Monitor`, and `PlatformProber` registration hook. |
| `netx` | IP/CIDR parsing (`ParsePrefixOrAddr` preserves `<96`-bit mapped IPv6), `CoalescePrefixes` supernet merging, `IsLoopbackBind`/`IsPrivateBind`/`ParseRemoteAddr`, `UnwrapTCPConn`/`CloseWrite` (up to 16 layers), socket buffer helpers, and zero-allocation 8 KiB-bounded `TrustedProxyMatcher`. |
| `netx/ssrf` | Zero-trust outbound `ValidateAddr`/`ValidateURL` (`DenyCIDRs > AllowCIDRs > BuiltinDefaultDeny`, NAT64 unwrapping, 6to4/Teredo/zone blocking), dual-record fail-closed `SafeDialer` with RFC 8305 Happy Eyeballs, and proxy-free redirect-safe HTTP `Transport`/`Client`. |
| `cryptox` | Versioned multi-`keyID` AES-256-GCM `SecretBox` (`WithPrefix`, `WithLegacyRawAAD`, `AuthenticateKeyID`, key zeroization via `Close()`), domain-separated HMAC-SHA256 `TokenRing`, `RandomID`/`RandomHex`, `ConstantTimeEqual`, and `RedactSecret`. |
| `httpx` | Strict `DecodeJSON`/`DecodeOptionalJSON` (bounded body, `DisallowUnknownFields`, EOF check), buffered `WriteJSON`, `WithMaxBodyBytes`, fail-closed `WithCORS` (never pairs `*` with `AllowCredentials`), `WithSecurityHeaders`, `ExtractBearerToken`, passive `ServeUntrusted`, and `HealthHandler`. |
| `httpx/sse` | `WriteJSON` emits a bounded (1 MiB), single-write UTF-8 SSE frame with compact JSON data and optional ID/event. The caller owns flushing, authorization and replay; stop on write errors. |
| `httpx/spa` | Embedded SPA and static asset host supporting precompressed `.gz` negotiation with streaming gunzip fallback, precomputed SHA-256 `ETag`/`304`, immutable directory caching, strict API/extension `404` isolation, `SharedFS` overlay, `IndexRewriter`, `NewModuleBundleHandler`, and loopback-only `NewDevLoopbackProxy`. |
| `pagex` | Generic `Page[T]` (`NewPage` never emits `null`), mutually exclusive `ParseQuery`/`ParseValues`, and optional HMAC-signed expiring `CursorCodec`. |
| `buildinfo` | Module version, VCS revision, and Go pseudo-version metadata resolver (`Resolve`). |
| `errx` | Secret-safe error wrapper (`SafeError`, preserves `errors.Is`/`As`) and non-sensitive `RecoverPanic` frame capture. |

### Optional Submodule

| Submodule | Dependencies | Summary |
| --- | --- | --- |
| `automem/sysprobe` | `fastkit v0.1.0-alpha.1`, `golang.org/x/sys` | Registers OS syscall memory probes for `darwin`, `ios` (system memory), BSD (`freebsd`/`openbsd`/`netbsd`/`dragonfly`), `windows` (Job Object / `GlobalMemoryStatusEx`), and Linux `sysinfo`/`statfs` fallbacks via `sysprobe.Enable()`. |

## Usage notes

- `FormatAuto` rejects malformed JSON starting with `{` and checks for later Clash directives. Keywords require explicit opt-in across formats and default to a limit of 256. Non-strict import skips an invalid sing-box rule as a whole.
- `NewHTTPClient` checks the URL on every request, including the first and those sent over reused connections. Use `client.CloseIdleConnections()` and avoid asserting `client.Transport` to `*http.Transport`. When using `NewTransport` directly, call `ValidateURL` for each request. Deny lists apply to both the NAT64 address and the embedded IPv4 address.
- Bare IPv6 literals stay intact. Use `[address]:port` to specify a port. Trusted proxies match IPv4-mapped prefixes of at least 96 bits as IPv4. Precompressed assets use separate strong ETags for gzip and identity responses.
- Recreate `Roots` after replacing an allowed directory. `Roots.OpenRoot` checks its identity. On Unix, `ReadFileWithin` rejects FIFOs without waiting for a writer.
- `RunPeriodic` keeps its timer after `Wake` closes. Republishing the current pointer through `TwoPhase` leaves it active. `Semaphore.Acquire` stops waiting on cancellation or a transition into memory danger.
- `Quota.CgroupRoot` bounds ancestor checks. Use keyed `Quota` literals. `UsageBytes` tracks the leaf and `AvailBytes` takes the minimum headroom across levels. By default, `UsagePct` tracks the highest pressure across levels. Supplying `ReadOSUsed` replaces hierarchical sampling. The `Read*ZeroAlloc` functions parse in fixed buffers. Opening files can still allocate.

## Quick Examples

### Strict Rule-Set Parsing & Zero-Alloc Matching

```go
rs, rep, err := ruleset.Parse(reader, ruleset.FormatAuto, ruleset.ParseOptions{
    Strict:        true,
    AllowKeywords: false, // reject rules containing keywords
})
if err != nil {
    return err
}
_ = rep

matcher, err := rs.CompileChecked()
if err != nil {
    return err
}
if matcher.MatchHost("api.example.com:443") {
    // matched host rule
}
```

### SSRF-Safe Outbound HTTP Client

```go
client := ssrf.NewHTTPClient(ssrf.Policy{
    Timeout:       10 * time.Second,
    AllowedPorts:  []string{"443"},
    MaxRedirects:  0, // block all 30x redirects
    NetworkStack:  ssrf.StackAuto,
})
resp, err := client.Get("https://api.example.com/v1/status")
```

### Durable Atomic File Writes

```go
res, err := fsx.WriteFileAtomicWithOptions(path, data, fsx.WriteOptions{
    Perm:     0o600,
    SyncFile: true,
    SyncDir:  true,
})
if err != nil {
    // If res.Renamed is true, the file is visible and directory sync failed.
    // On non-Unix platforms, errors.Is(err, errors.ErrUnsupported) detects missing sync support.
    return fmt.Errorf("write failed (renamed=%v): %w", res.Renamed, err)
}
```

### Versioned AES-256-GCM SecretBox

```go
box, err := cryptox.NewSecretBox("k2", map[string][]byte{
    "k1": oldKey32,
    "k2": activeKey32,
})
if err != nil {
    return err
}
defer box.Close()

env, err := box.Seal([]byte("secret"), []byte("scope:a"))
plain, err := box.Open(env, []byte("scope:a"))
```

### Memory Auto-Tuning (With Optional OS Probes)

```go
// Optional: call sysprobe.Enable() on macOS/iOS/BSD/Windows or when Linux
// sysinfo/statfs fallbacks are desired.
// sysprobe.Enable()

result := automem.AutoTune(automem.WithSystemRatio(0))
_ = result
```

The iOS probe reports system memory. An extension with a known process budget can supply the host-provided byte limit directly.

```go
result := automem.AutoTune(automem.WithProvider(func() automem.Quota {
    return automem.Quota{Source: automem.SourceJetsam, LimitBytes: budgetBytes}
}))
_ = result
```

## Development & Verification

```bash
# Vet and race-test root module only
make test-root

# Vet and race-test root module plus all submodules
make test-all

# Run benchmarks with allocation reporting
make bench

# Verify zero external dependencies in the root module
make check-root-deps
```

## License

[MIT](LICENSE)
