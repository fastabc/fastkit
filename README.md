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
| `httpx/spa` | Embedded SPA and static asset host supporting precompressed `.gz` negotiation with streaming gunzip fallback, precomputed SHA-256 `ETag`/`304`, immutable directory caching, strict API/extension `404` isolation, `SharedFS` overlay, `IndexRewriter`, `NewModuleBundleHandler`, and loopback-only `NewDevLoopbackProxy`. |
| `pagex` | Generic `Page[T]` (`NewPage` never emits `null`), mutually exclusive `ParseQuery`/`ParseValues`, and optional HMAC-signed expiring `CursorCodec`. |
| `buildinfo` | Module version, VCS revision, and Go pseudo-version metadata resolver (`Resolve`). |
| `errx` | Secret-safe error wrapper (`SafeError`, preserves `errors.Is`/`As`) and non-sensitive `RecoverPanic` frame capture. |

### Optional Submodule

| Submodule | Dependencies | Summary |
| --- | --- | --- |
| `automem/sysprobe` | `fastkit`, `golang.org/x/sys` | Registers OS syscall memory probes for `darwin`, `ios` (Jetsam), BSD (`freebsd`/`openbsd`/`netbsd`/`dragonfly`), `windows` (Job Object / `GlobalMemoryStatusEx`), and Linux `sysinfo`/`statfs` fallbacks via `sysprobe.Enable()`. |

## Quick Examples

### Strict Rule-Set Parsing & Zero-Alloc Matching

```go
rs, rep, err := ruleset.Parse(reader, ruleset.FormatAuto, ruleset.ParseOptions{
    Strict: true,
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
    // When res.Renamed is true, the new file is already visible on disk
    // and only the parent directory fsync failed.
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

## Development & Verification

```bash
# Vet and race-test root module only
make test-root

# Vet and race-test root module plus all submodules
make test-all

# Run benchmarks with allocation reporting
make bench

# Verify zero external dependencies in the root module
GOWORK=off go list -m all
```

## License

[MIT](LICENSE)
