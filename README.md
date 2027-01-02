# FastKit

[![Go Reference](https://pkg.go.dev/badge/github.com/fastabc/fastkit.svg)](https://pkg.go.dev/github.com/fastabc/fastkit)
[![CI](https://github.com/fastabc/fastkit/actions/workflows/ci.yml/badge.svg)](https://github.com/fastabc/fastkit/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/fastabc/fastkit)](https://github.com/fastabc/fastkit/releases)

[中文文档](README.zh.md)

FastKit is a lightweight Go infrastructure library providing reusable primitives for domain and IP matching, durable filesystem operations, bounded I/O, concurrency control, lifecycle orchestration, memory governance, SSRF-safe networking, authenticated encryption, strict TLS certificate serving/verification, strict HTTP helpers, and embedded SPA serving.

## Design Guarantees

- **Zero external dependencies in the root module**: `github.com/fastabc/fastkit` targets Go `1.25.0` and uses the Go standard library exclusively — zero `require` entries (not even `golang.org/x/sys`).
- **Isolated optional submodules**: platform syscall probes (`golang.org/x/sys`) live in standalone `automem/sysprobe` (explicit `sysprobe.Enable()`), dual-format GeoIP (MMDB v2 + `GeoIP.dat`) and GeoSite (`GeoSite.dat`) toolkit (`github.com/gaissmai/bart`, Go `1.26.0+`) lives in standalone [`geo`](geo/README.md), the single-file bbolt `objstore` backend (`go.etcd.io/bbolt`, Go `1.26.0+`) lives in standalone `objstore/bbolt`, and the etcd v3 `objstore` backend (`go.etcd.io/etcd/client/v3`, Go `1.26.0+`) lives in standalone `objstore/etcd`; the OpenTelemetry SDK and OTLP/HTTP exporters live in standalone [`observe/otel`](observe/otel/README.md) — keeping heavy third-party dependencies completely out of the root module.
- **Zero-allocation hot paths**: normalized lookups in `domainmatch`, `ruleset`, and `netx.TrustedProxyMatcher` perform `0 allocs/op`.
- **Explicit durability and fail-closed defaults**: atomic writes distinguish unsynced vs `SyncFile`/`SyncDir` guarantees (`WriteResult.Durable`), HTTP JSON helpers (`httpx.DecodeJSON`/`DecodeOptionalJSON`) run on `jsonx.DecodeOne` to reject duplicate keys, invalid UTF-8/surrogates, unknown fields, trailing values and oversized requests by default; `jsonx` offers explicit struct-fold, null and object policies. Denied CORS preflights grant no CORS permission; CORS is not authorization/CSRF. SSRF remains fail-closed and rule-set importers never conflate source and destination CIDRs.

## Requirements & Installation

- Root SDK: Go `1.25.0` or newer. The five optional modules in this source tree require Go `1.26.0` or newer.

```bash
go get github.com/fastabc/fastkit@v0.5.0
```

Optional cross-platform memory probe submodule (Go 1.26+, needed only for `darwin`/`ios`/`bsd`/`windows` OS memory probes or Linux `sysinfo`/`statfs` fallbacks):

```bash
go get github.com/fastabc/fastkit/automem/sysprobe@v0.5.0
```

Optional unified GeoIP (MMDB v2 + `GeoIP.dat`) and GeoSite (`GeoSite.dat`) submodule with `bart` (Go `1.26.0+`):

```bash
go get github.com/fastabc/fastkit/geo@v0.5.0
```

Optional embedded bbolt backend for single-node storage (Go `1.26.0+`):

```bash
go get github.com/fastabc/fastkit/objstore/bbolt@v0.5.0
```

Optional etcd v3 `objstore.Store` & `objstore.LeaseStore` submodule (requires Go `1.26.0+`, needed only for multi-node HA etcd storage):

```bash
go get github.com/fastabc/fastkit/objstore/etcd@v0.5.0
```

For direct OTLP/HTTP metrics and trace export, use the optional [`github.com/fastabc/fastkit/observe/otel`](observe/otel/README.md) module (Go `1.26.0+`). The optional module is released independently after its required root version is available. The root `observe/prom` adapter is sufficient for Prometheus scraping.

```bash
go get github.com/fastabc/fastkit/observe/otel@v0.5.0
```

## Packages

### Core Module (`github.com/fastabc/fastkit`)

| Package | Summary |
| --- | --- |
| `domainmatch` | GC `noscan` `FlatSuffixIndex`, build-time `SuffixMap[V]`, compact ASCII Aho-Corasick `ACMatcher`, checked `TryFreeze*` constructors, and RFC 6125 single-label wildcard matching / authority stripping (`StripAuthority`, `MatchWildcard*`, `ValidatePattern`). |
| `ruleset` | Immutable `HostSet`, merged-interval `IPSet` (preserving `<96`-bit IPv4-mapped IPv6 prefixes), and `Matcher` compilation with strict importers for canonical JSON, Clash line-oriented sets, and a sing-box JSON subset (binary `.mrs`/`.srs` decoding is excluded). |
| `fsx` | Filesystem writes with explicit rename/durability semantics (`WriteResult.Durable`, `SyncDir`/`SyncRootDir`, `WriteFileAtomicAt`); private non-symlink root helper (`OpenPrivateRoot`), Unix UID ownership checks (`OwnerPolicy`, `CheckOwner`, `ReadPolicy.Owner`, `PrivateRootOptions.Owner`), pinned-root protected regular-file reads, permissions and byte limits (`ReadRegularAt`, `ReadProtectedFile`), safe directory creation (`Roots.OpenOrCreateDir`), same-root exclusive lock (`AcquireDirLockAt`), immutable generations and guarded active-link publication (`StageDir`, `PromoteLink`). Existing `StageFileAtomic`, `AcquireLock`, `AcquireDirLock`, `AcquireLockContext`, `Roots.OpenRoot` and `ReadFileWithin` remain available. |
| `iox` | Bounded `ReadAllMax` reader and capacity-capped pools (`BufferPool`, `BytesPool`, 4-tier `TieredBytesPool`). |
| `jsonx` | Transport-independent single-value JSON decoding (`DecodeOne`, `DecodeBytes`), full byte/depth/EOF bounds, Unicode validity, top-level object/null policy, exact duplicate rejection or Unicode simple-fold collision rejection for typed structs, optional unknown-field rejection and safe error sentinels. |
| `syncx` | Jittered `Backoff` (`JitterHalf` / `JitterPlusHalf`, `ResetIfHealthy`), per-key `Coalescer` with `MaxLag`/`SwapHint`, context-aware `Gate`, panic-safe generic `Singleflight[K, V]` with independent waiter cancellation, dynamic `TokenBucket`, and 250 ms `CoarseNowNano`. |
| [`observe`](observe/) | Pure registry, counters, gauges, signed and nonnegative histograms, validated snapshots and bounded source composition. |
| `observe/prom` | Prometheus text exposition and HTTP handler; no OpenTelemetry dependency. |
| `observe/trace` | Standard-library W3C Trace Context parsing, propagation and local child spans. |
| `lifecycle` | `SignalContext`, idempotent phase-tracking `Shutdown`, two-phase atomic reload `TwoPhase[T]` with draining `Close(ctx)`, `PreparedChange`, panic-safe `RunPeriodic`. |
| `systemd` | Validate and render service units on any platform. Install, inspect and uninstall units on Linux using `systemctl`. |
| `systemd/daemon` | Linux service notifications, health probes and watchdog heartbeats. Cross-platform credential path resolution (`CredentialPath`) and `fsx`-protected reads (`ReadCredential`). |
| `automem` | Pure-stdlib Linux cgroup v1/v2 & `/proc` memory quota detection, `GOMEMLIMIT`/`GOGC` `AutoTune`, `ByteBudget`, lock-free pressure `Gate` (`NewGate(maxInflight, PressureSource)`), `Semaphore`, three-tier watermark `Monitor`, and `PlatformProber` registration hook. |
| `netx` | Strict `ParseAuthority` and `ParseExplicitBind` syntax, IP/CIDR parsing (`ParsePrefixOrAddr` preserves `<96`-bit mapped IPv6), `CoalescePrefixes`, `IsLoopbackBind`/`IsPrivateBind`/`ParseRemoteAddr`, TCP helpers, and zero-allocation 8 KiB-bounded `TrustedProxyMatcher`. |
| `netx/ssrf` | Zero-trust outbound `ValidateAddr`/`ValidateURL` (`DenyCIDRs > AllowCIDRs > BuiltinDefaultDeny`, strict `netx.ParseAuthority` host/port checking, well-known NAT64 unwrapping, unknown local-use NAT64 layouts and 6to4/Teredo/zone blocking), dual-record fail-closed `SafeDialer` with RFC 8305 Happy Eyeballs, and proxy-free redirect-safe HTTP `Transport`/`Client`. |
| `cryptox` | Versioned multi-`keyID` AES-256-GCM `SecretBox` (`WithPrefix`, `AuthenticateKeyID`, concurrency-safe `Close()` with error sentinels), external `KeyRing`/`FileKeyRing`/`StaticKeyRing`/`CachedKeyRing` (`FileKeyRingOf`, `KeyRingUnwrapper`, opt-in `OpenOrInitFileKeyRing` for private directories) with HKDF-SHA256 `DeriveSubKey`/`NewDomainKeyRing`, protected 32-byte key decoding (`DecodeKey32`, `ParseKey32String`, `ReadKey32File`), domain-separated HMAC-SHA256 `TokenRing`, `RandomID`/`RandomHex`/`RandomBase64URL`, `ConstantTimeEqual`, and `RedactSecret`. |
| [`tlsstore`](tlsstore/) | Serve and hot-reload exported PEM pairs with `OpenServingFileSource`; use `Store` and `Slot` for in-memory SNI routing. Also includes X.509 pair verification, ticket-key loading, loopback adoption probes and an RFC 8737 challenge hook. No issuer, DNS provider, or worker dependency. |
| `wal` | Crash-safe, exclusive-locked, rolling CRC32C write-ahead log (`16B` segment header + `24B` framed records) with zero-sleep leader-follower Group Commit, `Sync`/`Stats`/`NextSeq`, buffered recovery/replay, non-locking read-only inspection (`HasSegments`, `ReplayReadOnly` with live-tail tolerance), `Rotate`/`TruncateBefore`/`Reset` reclamation, torn-tail truncation, and fail-closed corruption checks. |
| `objstore` | Domain-neutral versioned `Store` & `LeaseStore` contracts (`Key.Validate`, `LeaseRequest.Validate`, `Range{NamePrefix}`, `MetaLister`, `ResumeWatcher`/`WatchFrom`/`SupportsResumeWatch`, `Follow`, `NewReadOnly`/`ErrReadOnly`/`IsReadOnly`, `LeaseStoreOf`, atomic `Apply` with `CheckOnly`, `View`/`Watch`, TTL object leases, `FenceError`), built-in `memory` (`NewWithOptions`), `file` (strict binary `FKM1`/`FKS1` `snapshot.fks`, lock-free background `Rotate+TruncateBefore` compaction, concurrent group-commit write pipeline, non-locking `HasState`/`OpenReadOnly`), `encrypted` (strict binary `FKE2`, AEAD cache, `ProtectAll`/`Kinds`, zero-decryption `ListMeta`, `RekeyWithReport`, `Close`), and `conformance` suites. |
| `httpx` | Exact `ParseOrigin`, clock-injected `ParseRetryAfter`, strict `jsonx`-backed `DecodeJSON`/`DecodeOptionalJSON` (`WithJSONOptions`, `WithAllowUnknownFields`), buffered `WriteJSON`, body limits, CORS/security headers, bearer extraction, passive content and health handlers. |
| `httpx/sse` | `WriteJSON` emits a bounded (1 MiB), single-write UTF-8 SSE frame with compact JSON data and optional ID/event. The caller owns flushing, authorization and replay; stop on write errors. |
| `httpx/spa` | Bounded embedded SPA/static asset serving (`AssetLimits`, validated gzip/CRC, bounded index/cache, representation-aware ETag), strict API/static 404 isolation, `SharedFS`, `IndexRewriter`, `NewModuleBundleHandler` and loopback-only development proxy. |
| `pagex` | Generic `Page[T]` (`NewPage` never emits `null`), mutually exclusive `ParseQuery`/`ParseValues`, and optional HMAC-signed expiring `CursorCodec`. |
| `buildinfo` | Module version, VCS revision, and Go pseudo-version metadata resolver (`Resolve`). Use `CollectComponents` for a host-selected component inventory and `FormatShortVersion` for display. |
| `errx` | Secret-safe error wrapper (`SafeError`, preserves `errors.Is`/`As`) and non-sensitive `RecoverPanic` frame capture. |

### Optional Submodules

| Submodule | Minimum Go | Dependencies | Summary |
| --- | --- | --- | --- |
| [`observe/otel`](observe/otel/README.md) | 1.26.0 | `fastkit`, OpenTelemetry SDK and OTLP/HTTP exporters | Explicit runtime for optional OTLP/HTTP metrics (including `observe.Source`) and traces; host-owned lifecycle, no global provider installation. |
| `automem/sysprobe` | 1.26.0 | `fastkit`, `golang.org/x/sys` | Registers OS syscall memory probes for `darwin`, `ios` (system memory), BSD (`freebsd`/`openbsd`/`netbsd`/`dragonfly`), `windows` (Job Object / `GlobalMemoryStatusEx`), and Linux `sysinfo`/`statfs` fallbacks via `sysprobe.Enable()`. |
| [`geo`](geo/README.md) | 1.26.0 | `fastkit`, `github.com/gaissmai/bart` | Zero-`mmap`, SIGBUS-safe GeoIP (MaxMind MMDB v2 + streaming `GeoIP.dat` with `bart.Table`) and GeoSite (`GeoSite.dat` with `domainmatch.ACMatcher`), 30s prefix cache, lock-free `atomic.Pointer` hot reload, and SSRF-safe streaming updater with curated presets. |
| `objstore/bbolt` | 1.26.0 | `fastkit`, `go.etcd.io/bbolt` | Embedded single-file bbolt B+Tree implementation of `objstore.Store`, `objstore.MetaLister`, `objstore.LeaseStore`, and `objstore.ResumeWatcher` with pinned private-root locking, zero-payload `ListMeta`, atomic lease fencing, `OpenReadOnly`, and `CompactTo`. |
| `objstore/etcd` | 1.26.0 | `fastkit`, `go.etcd.io/etcd/client/v3` | HA etcd v3 implementation of `objstore.Store`, `objstore.MetaLister`, `objstore.LeaseStore`, and `objstore.TransactionLimiter` with atomic `Holder+Token` lease fencing, server-side TTL object leases, plus reusable `etcdtest` local cluster helpers. |

## Usage notes

- `FormatAuto` rejects malformed JSON starting with `{` and checks for later Clash directives. Keywords require explicit opt-in across formats and default to a limit of 256. Non-strict import skips an invalid sing-box rule as a whole; strict object parsing rejects nulls and colliding typed fields. Invalid authority and zoned IP addresses do not match.
- `NewHTTPClient` checks the URL on every request, including the first and those sent over reused connections. Use `client.CloseIdleConnections()` and avoid asserting `client.Transport` to `*http.Transport`. When using `NewTransport` directly, call `ValidateURL` for each request. The well-known NAT64 /96 is checked against both the outer and embedded IPv4 deny lists; unknown local-use NAT64 layouts and opaque URLs are rejected. `SafeDialer` supports TCP/UDP; its `DialTimeout` bounds DNS and all connection attempts, and explicit localhost must resolve only to loopback.
- Legacy IP matching helpers keep bare IPv6 literals intact. Strict `ParseAuthority` and `ParseOrigin` require bracketed IPv6 by default and reject ambiguous numeric DNS names, wildcard/escaping, unsafe URI components, noncanonical syntax when requested, and malformed ports. `ParseExplicitBind` admits numeric IP:port, including port 0, but does not authorize listening on that network. Trusted proxies match IPv4-mapped prefixes of at least 96 bits as IPv4. Precompressed assets use separate strong ETags for gzip and identity responses.
- Recreate `Roots` after replacing an allowed directory. `Roots.ReadFile(path, maxBytes)` bounds a regular-file read and permits symlinks inside the pinned root; it does not check owner or permissions. Use `ReadRegularAt` for secrets. Protected reads require trusted directories/owners, reject observed links and special files, check opened identity/mode, and enforce actual byte limits; Unix uses nonblocking open. `OwnerOnly` accepts 0400/0600 and `GroupReadable` also accepts 0440/0640. Non-Unix systems require equivalent ACLs; hard links and concurrent trusted writers remain the operator's responsibility. Intentional version links are handled by pinning the selected generation first. `ReadFileWithin` keeps its intended rooted semantics and hardens non-directory/FIFO rejection.
- `StageDir` and `PromoteLink` run under the same stable root lock and require trusted cooperative writers. The target parent must already exist (the caller establishes its durability). Identical immutable generations can be replayed; never overwrite a different generation or stale expected link. If `Renamed=true` but `Durable=false`, the new active path may already be visible: read and reconcile under lock. Same-directory rename has atomic replacement semantics on Unix; non-Unix behavior follows the OS rename semantics. Directory fsync is unsupported on non-Unix in this API, so StageDir fails before publication; PromoteLink can report a completed rename and durability failure.
- Use `jsonx` for configuration requiring duplicate-key and depth policy. Default depth is 64 containers; malformed UTF-8 and unpaired UTF-16 surrogate escapes are rejected. Exact-key comparison preserves case-sensitive JSON map-member strings; `StructFold` rejects Unicode simple-fold-equivalent names for typed struct objects, not for map/raw/custom-decoder objects; it deliberately rejects even case-fold-equivalent struct tags and does not interpret numeric/custom map-key collisions. Top-level `RejectNull` does not reject nested null. Errors contain no untrusted field names or reader/decoder details. On a typed decoding error discard the destination; ordinary decoding may partially populate it. `httpx.DecodeJSON` and `httpx.DecodeOptionalJSON` delegate directly to `jsonx.DecodeOne` with `DisallowUnknownFields: true` by default and accept `httpx.WithJSONOptions` for explicit policy tuning.
- `RandomBase64URL(n)` takes a positive trusted raw byte count, not a character count; caller bounds allocation and protects the returned token. Drain concurrent users before closing SecretBox/TokenRing; raw key buffers are cleared, not necessarily standard-library expanded cipher state. `ParseRetryAfter` parses one field value with an explicit clock and returns an error for absent/malformed/overflow values; host retry policy and duplicate headers remain the caller's choice.
- The bounded SPA defaults are 4096 files (directories separately bounded), 128 MiB total raw distribution, 32 MiB per raw file, 256 MiB expanded gzip, 2 MiB raw/rewritten index, and 8 MiB index-cache bytes. Select tighter `AssetLimits` for smaller applications. Distribution and SharedFS aggregate limits are verified at construction; dynamic or mutable assets are rechecked against per-asset budgets before responding. Reconstruct the handler to refresh aggregate inventory/index. Custom filesystems must support bounded listing through `fs.ReadDirFile`, as standard embed.FS/DirFS do. This scan and byte budget are not filesystem authorization or runtime symlink containment. Use immutable trusted embed.FS, a pinned `os.OpenRoot(dir).FS()`, or an operator-controlled immutable directory; mutable `os.DirFS` can follow links beyond its directory. Keep untrusted writers/uploads outside public assets and authorize bundle identity in the host.
- CORS rejects repeated/conflicting permission headers and disallowed preflights; ordinary disallowed requests reach the application without CORS permission. Bearer extraction rejects repeated credentials, not an authentication decision. Health checks share a deadline, fail on missing/duplicate/expired checks and must honor the supplied context.
- Signed cursors reject noncanonical encodings, expire at the exact Unix-second boundary and remain bound to the supplied context; unsigned cursors do not authenticate. Bound external cursor inputs before decoding. Pagination rejects offset-plus-limit overflow.
- `RunPeriodic` checks context before each callback and keeps its timer after `Wake` closes. Republishing the current pointer through `TwoPhase` leaves it active. `Semaphore.Acquire` stops waiting on cancellation or a transition into memory danger.
- `Quota.CgroupRoot` bounds ancestor checks. Use keyed `Quota` literals. `UsageBytes` tracks the leaf and `AvailBytes` takes the minimum headroom across levels. By default, `UsagePct` tracks the highest pressure across levels. Supplying `ReadOSUsed` replaces hierarchical sampling. The `Read*ZeroAlloc` functions parse strict decimal counters in fixed buffers. Opening files can still allocate. ByteBudget saturates at MaxInt64 (TryAdd rejects overflow); Monitor orders warning/danger thresholds and clamps hysteresis so zero usage recovers. TokenBucket rejects invalid nonfinite or negative rates; valid zero rate retains only the initial burst.

### Bounded object queries and fenced writes

`objstore.Range{Scope: "tenant", Kind: "config", Limit: 10, KeysOnly: true}` returns the first matching keys and revisions in decoded scope/kind/name order; it does not expose payload, labels, logical timestamps or lease IDs. `ListMeta` without `KeysOnly` retains full metadata. `View` uses one revision; `Watch`/`Follow` reject truncated or projected ranges. `Apply` supports leased create/update and ordinary `CheckOnly` preconditions in the same atomic transaction. A rejected fence or expired lease changes no objects. Check `objstore.IsFenceRejected(err)` before retrying a conflict: a `*objstore.FenceError` matches both `objstore.ErrFenceRejected` and `objstore.ErrConflict`, and the rejected token must not be retried. Existing WAL records remain readable. WAL v1 recovers the complete record prefix, not an all-or-nothing multi-frame batch after a crash. File stores reserve lease ID ranges across reopen; before upgrading an old snapshot, quiesce old writers and invalidate outstanding legacy lease handles. If a directory sync previously failed after creating ancestors, a repeated write alone cannot establish their durability; sync the private parent chain back to a verified durable parent before considering recovery complete. For private file replacement, use `fsx.WriteFileAtomicAt` on the root returned by `OpenPrivateRoot` and inspect both `Renamed` and `Durable`.

Use `file.OpenReadOnly` for a frozen point-in-time snapshot. The snapshot retains object lease IDs across TTLs. Reopen to refresh it. `objstore.NewReadOnly(live)` follows the live store. An ordinary `Put` or `UpdateJSON` detaches the prior lease. Use `PutWithLease` with the observed revision and lease ID to keep the binding. A closed watch requires a new `View` before resuming. The cursor is exclusive and can be ahead of the current revision.

`lifecycle.TwoPhase` owns each published instance. Repeating the current pointer is safe. After switching away, construct a fresh instance for rollback. A drain callback must honor cancellation.

### systemd services

`systemd.Render` accepts canonical absolute Linux paths on any platform. Durations must be nonnegative whole microseconds. Zero omits the directive. `Dirs` selects state, configuration and log directories independently; each selected directory defaults to mode `0750`. By default, long-running services use `DefaultHardening()` and `TypeOneShot` omits sandbox directives. Set `HardeningMode` to `HardeningDisabled` to opt out. With `HardeningCustom`, supply nonempty `Hardening` options. Only those options are rendered. Start with a copy of `DefaultHardening()` to adjust individual defaults.

```go
spec := systemd.ServiceSpec{
    Name: "example", Type: systemd.TypeNotify,
    ExecStart: "/usr/bin/example", Restart: "on-failure",
    RestartDelay: 3 * time.Second, StopTimeout: time.Minute,
    WatchdogTimeout: 30 * time.Second,
    Dirs: systemd.ManagedDirs{State: systemd.ManagedDir{Name: "myapp"}},
}
mgr := systemd.Manager{}
result, err := mgr.Install(ctx, spec, systemd.InstallOptions{Enable: true, Start: true})
if err != nil {
    return fmt.Errorf("install %s (written=%t, enabled=%t): %w", result.Path, result.Written, result.Enabled, err)
}
```

On Linux the zero-value `Manager` uses `/etc/systemd/system`. Reserve `InstallRaw` for trusted, pre-rendered units. For any `UnitDir`, the manager verifies the actual loaded fragment before name-based operations. Custom units are linked and reloaded before enabling; foreign unit files are refused unless explicitly adopted via the expected fragment. Use `Manager.Reload` to retry a reload after a completed write/removal. Serialize changes to the same unit. `Install` and `Uninstall` report completed steps even on error. Later failures do not roll back writes. A failed stop or disable leaves the file in place. Uninstalling an absent file succeeds with `Removed` false. `WriteStatus` forwards stdout and stderr separately.

Inside the service, import `github.com/fastabc/fastkit/systemd/daemon`. Use `NotifyReady`, `NotifyReloading`, `NotifyStopping` and `NotifyStatus` for status updates. Reserve `NotifyRaw` for trusted protocol fields. `WatchdogTimeout()` reports the full timeout. `stop := daemon.StartWatchdog(ctx, daemon.WatchdogOptions{Healthy: probe, OnError: report})` attempts a heartbeat every half timeout. Probes must honor cancellation. False or late probes suppress that heartbeat. Failed sends call `OnError` and retry on the next tick. Callbacks run serially and must return promptly. Call `stop()` outside callbacks to wait for exit. Notifications and watchdogs are no-ops outside Linux. `CredentialPath` only resolves the filename under `CREDENTIALS_DIRECTORY`; prefer `ReadCredential(name, maxBytes)` to read credentials through `fsx.ReadProtectedFile` (`GroupReadable`, `OwnerCurrentUserOrRoot`) with symlink, FIFO and size protection. `ReadCredentialOrEnv` uses the environment only when no credential name was selected. A named but unreadable or blank credential fails closed.

## Quick Examples

### Expose application metrics (`observe`)

Import `github.com/fastabc/fastkit/observe` for the dependency-light registry and `github.com/fastabc/fastkit/observe/prom` only for exposition. The separate `observe/trace` package provides W3C propagation without the OTel SDK. Register each series once at startup; call `done.Inc()` when a job finishes. Use a finite set of label values such as queue names, never job IDs or user input.

```go
func registerMetrics(admin *http.ServeMux) (*observe.Counter, error) {
	r := observe.NewRegistry()
	done, err := r.Counter("jobs_completed_total", "Jobs completed successfully.",
		observe.Label{Name: "queue", Value: "default"})
	if err != nil {
		return nil, err
	}
	admin.Handle("/metrics", prom.Handler(r))
	return done, nil
}
```

Mount the handler on a private admin server, not the public application mux. The host owns the listener, access control and shutdown. For a same-host scraper, bind to loopback (e.g. `127.0.0.1:9464`); no global registry, listener or background exporter starts automatically.

Prometheus can scrape `/metrics` directly. For an [OpenTelemetry Collector](https://opentelemetry.io/docs/collector/configuration/) on the same network namespace, point its `prometheus` receiver's scrape job at `127.0.0.1:9464` and enable that receiver in the metrics pipeline. The Collector, not the application, handles onward export. For direct OTLP/HTTP metrics or tracing, opt into [`observe/otel`](observe/otel/README.md); the root package does not import the OTel SDK.

### Serve a rotating certificate (`tlsstore`)

Use this when another process already issues the certificate. Pass an absolute, operator-controlled directory containing `current/fullchain.pem` and `current/privkey.pem`; `current` may point to an immutable generation **inside** that directory. Set `roots` to your CA pool, or use `nil` for system trust. Imports: `context`, `crypto/tls`, `crypto/x509`, `path/filepath`, and `github.com/fastabc/fastkit/tlsstore`.

```go
func servingTLS(ctx context.Context, dir, host string, roots *x509.CertPool) (*tls.Config, func(), error) {
    src, err := tlsstore.OpenServingFileSource(ctx, tlsstore.ServingFileOptions{
        RootDir: dir, ServerName: host, TrustRoots: roots,
        CertPath: filepath.Join(dir, "current", "fullchain.pem"),
        KeyPath:  filepath.Join(dir, "current", "privkey.pem"),
    })
    if err != nil { return nil, nil, err }
    return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: src.GetCertificate}, src.Stop, nil
}
```

Pass the returned config to your TLS listener. Initial validation is synchronous. By default, the source polls every 10 minutes; set `Interval` to override it. An invalid replacement leaves the previous certificate available only while its verified path is valid. After draining the listener, call the returned stop function. This reloads locally served PEM files; it does **not** renew certificates or authorize HTTP requests.

### Protected Configuration and Strict Input

```go
raw, err := fsx.ReadProtectedFile(configPath, fsx.ReadPolicy{ // clean absolute path
    MaxBytes: 64 << 10, Permissions: fsx.OwnerOnly, RequireNonEmpty: true,
})
if err != nil { return err }
err = jsonx.DecodeBytes(raw, 64<<10, &cfg, jsonx.Options{
    RequireObject: true, RejectNull: true, DisallowUnknownFields: true,
    MaxDepth: 32, DuplicateKeys: jsonx.StructFold,
})
if err != nil { return err }
origin, err := httpx.ParseOrigin(cfg.PublicOrigin, httpx.OriginOptions{
    HTTPSOnly: true, Authority: netx.AuthorityOptions{RequireCanonical: true},
})
// The application must separately authorize origin.Canonical and request Host.
```

### Versioned Directory Publication

```go
root, err := os.OpenRoot(trustedDir) // trustedDir and versions/ already exist
if err != nil { return err }
defer root.Close()
lock, err := fsx.AcquireDirLockAt(root)
if err != nil { return err }
defer lock.Release()
err = fsx.StageDir(root, "versions/v1", []fsx.StagedFileSpec{
    {Name: "config", Data: payload, Perm: 0600},
})
if err != nil { return err }
result, err := fsx.PromoteLink(root, "current", "versions/v1", "") // expect absent
// If result.Renamed, reconcile the visible link even when fsync failed.
```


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

# Run benchmarks with allocation reporting / enforce 0 allocs/op on hot paths
make bench
make bench-guard

# Verify formatting, dependency boundaries, host purity, Markdown links, go.mod tidiness, and tooling tests
make check

# Run pinned golangci-lint and govulncheck across all modules
make lint
make vulnerabilities

# Verify exact root and opt-in submodule dependencies
make check-root-deps check-submodule-deps

# Compile production and test packages for five targets (not remote execution)
make check-platforms

# Run the root release gates using the exact minimum Go.
make release-check GO="$GO125" API_GO="$PROJECT_GO" FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.5.0 BASE=v0.4.0 RELEASE_SHA="$(git rev-parse HEAD)"
```

[v0.5.0](CHANGELOG.md#v050) covers the root and five independently versioned SDKs. Install only the modules you use: upgrading the root alone does not install or upgrade adapters. Tags follow the dependency order (root first, then adapters).

See [release qualification](docs/releasing.md) and [repository tooling](tools/README.md) for the exact Go 1.25 baseline, isolated consumers, CI gates, and nested-module tags.

## License

[MIT](LICENSE)
