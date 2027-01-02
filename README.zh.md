# FastKit

[![Go Reference](https://pkg.go.dev/badge/github.com/fastabc/fastkit.svg)](https://pkg.go.dev/github.com/fastabc/fastkit)
[![CI](https://github.com/fastabc/fastkit/actions/workflows/ci.yml/badge.svg)](https://github.com/fastabc/fastkit/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/fastabc/fastkit)](https://github.com/fastabc/fastkit/releases)

[English](README.md)

FastKit 是一个轻量级 Go 基础设施库，提供域名/IP 匹配、可分级持久化的文件原子操作、有界 I/O 与缓冲池、并发控制、生命周期编排、内存治理、SSRF 安全外呼、版本化信封加密、严格 TLS 证书托管与校验、严格 HTTP 基础设施以及嵌入式 SPA 托管等通用原语。

## 设计保证

- **根模块绝对零第三方依赖**：`github.com/fastabc/fastkit` 固定 `go 1.25.0` 基线，仅使用 Go 标准库——根 `go.mod` 不包含任何 `require`（连 `golang.org/x/sys` 也不进入根模块）。
- **重依赖与系统调用严格隔离**：需要 `golang.org/x/sys` 的跨平台内存探针隔离在独立子模块 `automem/sysprobe`（经 `sysprobe.Enable()` 显式注册，无 `init()` 副作用）；需要 `github.com/gaissmai/bart` 的双格式 GeoIP（MMDB v2 + `GeoIP.dat`）与 GeoSite（`GeoSite.dat`）工具隔离在独立子模块 [`geo`](geo/README.zh.md)（Go `1.26.0+`）；需要 `go.etcd.io/bbolt` 的单机大容量 B+Tree 存储驱动隔离在独立子模块 `objstore/bbolt`（Go `1.26.0+`）；需要 `go.etcd.io/etcd/client/v3` 的高可用 etcd 存储驱动隔离在独立子模块 `objstore/etcd`（Go `1.26.0+`）；OpenTelemetry SDK 及 OTLP/HTTP 导出器隔离在独立子模块 [`observe/otel`](observe/otel/README.zh.md)，绝不反向污染根模块。
- **热路径零分配**：`domainmatch`、`ruleset` 与 `netx.TrustedProxyMatcher` 的规范化查询路径均保持 `0 allocs/op`。
- **显式持久化与默认 fail-closed**：原子写显式区分无 `fsync` 与 `SyncFile`/`SyncDir` 保证（`WriteResult.Durable`）；HTTP JSON 入口（`httpx.DecodeJSON`/`DecodeOptionalJSON`）已统一收口至 `jsonx.DecodeOne`，默认拒绝精确重复键、无效 UTF-8/孤立代理项、未知字段、多值和超限请求，并可显式启用结构体折叠、null 和 object 策略。拒绝的 CORS 预检不会授予跨域访问权限，但 CORS 不等于鉴权或 CSRF；SSRF 保持 fail-closed，规则集不混淆来源与目标 CIDR。

## 环境要求与安装

- 根 SDK 需要 Go `1.25.0` 及以上；当前源码中的五个可选子模块均需要 Go `1.26.0` 及以上。

```bash
go get github.com/fastabc/fastkit@v0.5.0
```

可选内存探针（需 Go 1.26+，仅在需要 `darwin`/`ios`/`bsd`/`windows` 平台内存探测或 Linux `sysinfo`/`statfs` 回退时引入）：

```bash
go get github.com/fastabc/fastkit/automem/sysprobe@v0.5.0
```

可选统一 GeoIP（MMDB v2 + `GeoIP.dat`）与 GeoSite（`GeoSite.dat`）子模块（基于 `bart`，需 Go `1.26.0+`）：

```bash
go get github.com/fastabc/fastkit/geo@v0.5.0
```

可选的单机 bbolt 存储驱动需要 Go `1.26.0+`：

```bash
go get github.com/fastabc/fastkit/objstore/bbolt@v0.5.0
```

可选 etcd v3 存储驱动子模块（需 Go `1.26.0+`，仅在多实例 HA 接入 etcd 时引入）：

```bash
go get github.com/fastabc/fastkit/objstore/etcd@v0.5.0
```

需要直接导出 OTLP/HTTP 指标与链路追踪时，使用独立 [`github.com/fastabc/fastkit/observe/otel`](observe/otel/README.zh.md)（Go `1.26.0+`）。该子模块在所需根版本可用后独立验收发布；仅需 Prometheus 抓取时使用 `observe/prom` 即可。

```bash
go get github.com/fastabc/fastkit/observe/otel@v0.5.0
```

## 包一览

### 主模块（`github.com/fastabc/fastkit`）

| 包 | 职责说明 |
| --- | --- |
| `domainmatch` | GC `noscan` 无指针 `FlatSuffixIndex`、构建期 `SuffixMap[V]`、紧凑 ASCII Aho-Corasick `ACMatcher`、带容量/长度溢出校验的 `TryFreeze*` 以及 RFC 6125 单级通配符匹配与 authority 解析（`StripAuthority`、`MatchWildcard*`、`ValidatePattern`）。 |
| `ruleset` | 不可变 `HostSet`、区间合并 `IPSet`（保留 `<96` 位 IPv4-mapped IPv6 语义）及 `Matcher` 编译；支持严格校验的 canonical JSON、Clash 行式文本及 sing-box JSON 子集导入（不包含 `.mrs`/`.srs` 二进制解码）。 |
| `fsx` | 显式文件写入/rename 与持久化边界（`WriteResult.Durable`、`SyncDir`/`SyncRootDir`）；私有非软链根目录打开（`OpenPrivateRoot`）、Unix 属主校验（`OwnerPolicy`、`CheckOwner`、`ReadPolicy.Owner`、`PrivateRootOptions.Owner`）、固定根目录安全读常规文件（`ReadRegularAt`、`ReadProtectedFile`），权限策略和有界读取；受控目录创建（`Roots.OpenOrCreateDir`）、同根排他锁（`AcquireDirLockAt`）、不可变代次及守卫式 active link 发布（`StageDir`、`PromoteLink`）。保留 `StageFileAtomic`、`AcquireLock`、`AcquireDirLock`、`AcquireLockContext`、`Roots.OpenRoot`、`ReadFileWithin`。 |
| `iox` | 有界全量读取 `ReadAllMax` 与容量封顶池（`BufferPool`、`BytesPool`、4 档 `TieredBytesPool`）。 |
| `jsonx` | 传输无关单值 JSON 解码（`DecodeOne`、`DecodeBytes`）、完整字节/深度/EOF 限制、Unicode 校验、顶层 object/null 策略、精确重复键与结构体 Unicode SimpleFold 等价键拒绝、可选拒绝未知字段、脱敏错误。 |
| `syncx` | 双抖动模式 `Backoff`（`JitterHalf` / `JitterPlusHalf`、`ResetIfHealthy`）、支持 `MaxLag`/`SwapHint` 的按 key 事件合并 `Coalescer`、`context` 感知 `Gate`、支持等待者独立取消与 panic 恢复的泛型 `Singleflight[K, V]`、动态 `TokenBucket` 与 250 ms 粗粒度时钟 `CoarseNowNano`。 |
| [`observe`](observe/) | 纯指标注册表、计数器、Gauge、可声明非负的直方图、有界快照与 Source 组合。 |
| `observe/prom` | Prometheus 文本与 HTTP 抓取，不引入 OpenTelemetry。 |
| `observe/trace` | 标准库 W3C Trace Context 解析、传播及本地子 span。 |
| `lifecycle` | `SignalContext`、幂等阶段追踪 `Shutdown`、带优雅排空 `Close(ctx)` 的两阶段原子热切 `TwoPhase[T]`、`PreparedChange`、panic 安全周期循环 `RunPeriodic`。 |
| `systemd` | 跨平台校验和渲染服务单元，在 Linux 上通过 `systemctl` 安装、查询和卸载。 |
| `systemd/daemon` | Linux 服务通知、健康探针与看门狗心跳，跨平台解析凭据路径（`CredentialPath`）与经 `fsx` 保护的凭据读取（`ReadCredential`）。 |
| `automem` | 纯 stdlib 的 Linux cgroup v1/v2 与 `/proc` 内存配额探测、`GOMEMLIMIT`/`GOGC` `AutoTune`、`ByteBudget`、无锁压力闸门 `Gate`（统一 `NewGate(maxInflight, PressureSource)`）、`Semaphore`、三态水位 `Monitor` 以及 `PlatformProber` 注册点。 |
| `netx` | 严格 `ParseAuthority`、`ParseExplicitBind` 语法，IP/CIDR 解析（`ParsePrefixOrAddr` 保留 `<96` 位映射 IPv6）、`CoalescePrefixes`、`IsLoopbackBind`/`IsPrivateBind`/`ParseRemoteAddr`、TCP 辅助及 0 分配、8 KiB 预算的 `TrustedProxyMatcher`。 |
| `netx/ssrf` | 零信任外呼 `ValidateAddr`/`ValidateURL`（严格 `DenyCIDRs > AllowCIDRs > BuiltinDefaultDeny`、复用 `netx.ParseAuthority` 拦截数字别名与前导零端口、已知 /96 NAT64 解包、拒绝未知 local-use NAT64 布局、阻断 6to4/Teredo/zone ID）、双记录 fail-closed 与 RFC 8305 Happy Eyeballs 的 `SafeDialer`，以及禁代理、默认阻断重定向的 HTTP `Transport`/`Client`。 |
| `cryptox` | 多 `keyID` 版本化 AES-256-GCM `SecretBox`（支持 `WithPrefix`、`AuthenticateKeyID`、并发安全 `Close()` 及导出错误哨兵）、外部 `KeyRing`/`FileKeyRing`/`StaticKeyRing`/`CachedKeyRing`（`FileKeyRingOf`、`KeyRingUnwrapper`；私有目录可显式使用 `OpenOrInitFileKeyRing` 初始化）与 HKDF-SHA256 `DeriveSubKey`/`NewDomainKeyRing` 域子密钥派生、受保护 32 字节密钥解析与加载（`DecodeKey32`、`ParseKey32String`、`ReadKey32File`）、长度前缀域分离 `TokenRing`、`RandomID`/`RandomHex`/`RandomBase64URL`、`ConstantTimeEqual` 与 `RedactSecret`。 |
| [`tlsstore`](tlsstore/) | `OpenServingFileSource` 从导出的 PEM 提供证书并热加载；`Store` 和 `Slot` 用于内存 SNI 路由。另提供 X.509 密钥对验证、会话票据密钥加载、回环采纳探针和 RFC 8737 握手钩子。不依赖签发器、DNS 服务商或 Worker。 |
| `wal` | 崩溃安全、排他锁保护的滚动分段 CRC32C 预写日志（16B 段头 + 24B 记录帧），内置无人工睡眠 leader-follower Group Commit、`Sync`/`Stats`/`NextSeq`、缓冲恢复与回放、无锁只读探测与活尾容错回放（`HasSegments`、`ReplayReadOnly`）、`Rotate`/`TruncateBefore`/`Reset` 整段回收、尾残写安全截断与中部损坏 fail-closed。 |
| `objstore` | 领域中立的版本化 `Store` 与 `LeaseStore` 契约（`Key.Validate`、`LeaseRequest.Validate`、`Range{NamePrefix}`、`MetaLister`、`ResumeWatcher`/`WatchFrom`/`SupportsResumeWatch`、`Follow`、`NewReadOnly`/`ErrReadOnly`/`IsReadOnly`、`LeaseStoreOf`、`Apply`/`CheckOnly` 原子事务、`View`/`Watch`、TTL 对象租约与 `FenceError`），内置零依赖 `memory`（`NewWithOptions`）、`file`（严格二进制 `FKM1`/`FKS1` `snapshot.fks`、无锁后台 `Rotate+TruncateBefore` 压缩、并发写 Group Commit 流水线、无锁 `HasState`/`OpenReadOnly`）、`encrypted`（严格二进制 `FKE2`、AEAD 缓存、`ProtectAll`/`Kinds`、零解密 `ListMeta`、`RekeyWithReport`、`Close`）与 `conformance` 一致性测试套件。 |
| `httpx` | 精确 `ParseOrigin`、可指定时钟的 `ParseRetryAfter`，统一由 `jsonx.DecodeOne` 驱动的严格 `DecodeJSON`/`DecodeOptionalJSON`（支持 `WithJSONOptions`、`WithAllowUnknownFields`）、先编码后写响应、请求体限制、CORS/安全头、Bearer 提取、被动内容及健康 Handler。 |
| `httpx/sse` | `WriteJSON` 将压紧的 JSON、可选 ID 和事件名一次写成 UTF-8 SSE 帧，上限 1 MiB。刷新、鉴权与重放由调用方负责；写失败时停止发送。 |
| `httpx/spa` | 有界 SPA/静态资源服务（`AssetLimits`、gzip/CRC 验证、index/cache 限制、按表示形式校验 ETag）、API/静态 404 隔离、`SharedFS`、`IndexRewriter`、`NewModuleBundleHandler` 和仅限回环开发代理。 |
| `pagex` | 泛型 `Page[T]`（`NewPage` 永不输出 `null`）、互斥查询参数校验 `ParseQuery`/`ParseValues` 与可选 HMAC 签名过期游标 `CursorCodec`。 |
| `buildinfo` | 统一的模块版本、VCS revision 与 Go pseudo-version 元数据解析器（`Resolve`）；`CollectComponents` 按宿主清单汇总组件，`FormatShortVersion` 提供短展示版本。 |
| `errx` | 隐藏底层敏感文本且保留 `errors.Is`/`As` 的 `SafeError`，以及省略 panic 值的 `RecoverPanic` 调用栈首帧捕获。 |

### 可选独立子模块

| 子模块 | 最低 Go | 依赖 | 职责说明 |
| --- | --- | --- | --- |
| [`observe/otel`](observe/otel/README.zh.md) | 1.26.0 | `fastkit`、OpenTelemetry SDK 与 OTLP/HTTP 导出器 | 独立 OTLP/HTTP 指标（含 `observe.Source`）与追踪导出运行时；由宿主管理生命周期，不安装全局 Provider。 |
| `automem/sysprobe` | 1.26.0 | `fastkit`、`golang.org/x/sys` | 通过 `sysprobe.Enable()` 显式注册 `darwin`、`ios`（系统内存）、BSD（`freebsd`/`openbsd`/`netbsd`/`dragonfly`）、`windows`（Job Object / `GlobalMemoryStatusEx`）以及 Linux `sysinfo`/`statfs` 回退探针。 |
| [`geo`](geo/README.zh.md) | 1.26.0 | `fastkit`、`github.com/gaissmai/bart` | 无 `mmap` 防 `SIGBUS` 的 GeoIP（MMDB v2 + `bart.Table` 流式 `GeoIP.dat`）与 GeoSite（`domainmatch.ACMatcher` `GeoSite.dat`），含 30s 前缀缓存、无锁 `atomic.Pointer` 热重载与 SSRF 安全流式更新器。 |
| `objstore/bbolt` | 1.26.0 | `fastkit`、`go.etcd.io/bbolt` | 嵌入式单文件 bbolt B+Tree 存储实现（`objstore.Store`、`objstore.MetaLister`、`objstore.LeaseStore`、`objstore.ResumeWatcher`），具备私有根锚定排他锁、零载荷 `ListMeta`、同事务原子租约围栏、`OpenReadOnly` 与 `CompactTo`。 |
| `objstore/etcd` | 1.26.0 | `fastkit`、`go.etcd.io/etcd/client/v3` | 高可用 etcd v3 存储实现（`objstore.Store`、`objstore.MetaLister`、`objstore.LeaseStore`、`objstore.TransactionLimiter`），支持同事务原子 `Holder+Token` 租约栅栏、服务端 TTL 对象租约及可复用 `etcdtest` 本地集群测试助手。 |

## 调用约定

- `FormatAuto` 遇到以 `{` 开头的无效 JSON 会报错，识别 Clash 时会检查后续指令。所有格式的关键词都需显式启用，默认上限为 256。非严格模式会整条跳过无效的 sing-box 规则；严格对象解码拒绝 null 和结构体等价字段冲突，无效 authority 与带 zone 的 IP 不匹配。
- `NewHTTPClient` 每次发送前都会校验 URL，包括首跳和复用连接。请通过 `client.CloseIdleConnections()` 释放空闲连接，避免将 `client.Transport` 断言为 `*http.Transport`。单独使用 `NewTransport` 时需自行逐次调用 `ValidateURL`。已知 /96 NAT64 的外层与内嵌 IPv4 均受拒绝列表约束。
- 旧 IP 匹配函数仍将裸 IPv6 当作完整主机。严格 `ParseAuthority` / `ParseOrigin` 默认要求 IPv6 使用括号，拒绝数字别名、通配符、转义、非法 URI 成分与端口，可要求输入本身即规范形式。`ParseExplicitBind` 仅接受数字 IP:port（端口 0 合法），不承担网络监听授权。可信代理的 IPv4 映射前缀在掩码长度至少为 96 位时按 IPv4 匹配。预压缩资源的 gzip 和原文使用不同的强 ETag。
- 受信目录被替换后须重新创建 `Roots`。新安全读原语要求可信目录与所有者，拒绝观察到的软链和特殊文件，核对打开前后文件身份/权限、实际字节数；Unix 非阻塞打开。`OwnerOnly` 为 0400/0600，`GroupReadable` 另允许 0440/0640；非 Unix 由调用方保证等效 ACL，硬链接和可信发布者并发修改不由本原语授权/序列化。故意使用版本软链时先固定目标代次；旧 `ReadFileWithin` 保留有意固定根/目录语义，并加固非目录与 FIFO 拒绝。 `Roots.ReadFile(path, maxBytes)` 在固定根目录内有界读取普通文件，允许根内软链，但不检查属主和权限；读取秘密文件请用 `ReadRegularAt`。
- `SafeDialer` 仅支持 TCP/UDP，`DialTimeout` 包含 DNS 与全部拨号；显式 localhost 只能解析至 loopback。拒绝未知 local-use NAT64 布局和 opaque URL。
- `StageDir` / `PromoteLink` 必须在同一稳定根锁内运行，写入方协作。目标父目录必须已存在，由调用方保证创建父目录的持久化；相同代次可幂等重放；不同内容或过期预期 active link 拒绝。若 `Renamed=true`、`Durable=false`，新代次可能已可见，锁内回读确认，不能盲回滚。同目录 rename 仅在 Unix 上保证原子替换，非 Unix 遵循 OS rename 语义。此 API 非 Unix 不支持目录 fsync：StageDir 在发布前失败，PromoteLink 则可能已 rename 但报告持久化失败。
- 需重复键和深度策略的配置使用 `jsonx`。默认深度 64 层容器，拒绝无效 UTF-8 与孤立 UTF-16 surrogate 转义；默认 exact 保留 JSON map 成员字符串大小写敏感。`StructFold` 仅对普通 Go struct 解码对象拒绝 Unicode SimpleFold 等价键，map/raw/custom decoder 保留精确字符串比较；即使 struct tag 仅大小写等价也拒绝，不推断数字/自定义 map 键的语义碰撞。顶层 `RejectNull` 不拒绝嵌套 null；错误不复述不可信字段名及读取/自定义解析细节。类型解码失败可能已部分赋值，出错时丢弃目标值；`httpx.DecodeJSON` 与 `httpx.DecodeOptionalJSON` 已统一委托至 `jsonx.DecodeOne`（默认 `DisallowUnknownFields: true`），并支持通过 `httpx.WithJSONOptions` 显式定制解码策略。
- `RandomBase64URL(n)` 中 n 是可信的正随机原始字节数（不是字符数），调用方限制分配规模并保护返回 token。关闭 SecretBox/TokenRing 前须等待并发使用者退出，仅保证清理自身的原始密钥缓冲，不宣称标准库扩展密钥状态清零；`ParseRetryAfter` 使用显式时钟解析单个字段值，缺失/非法/溢出返回错误，重复头或调用方重试策略不在该原语内。
- SPA 有界默认：4096 文件（另限目录数）、128 MiB 总原始字节、32 MiB 单原始文件、256 MiB gzip 展开、2 MiB 原始/重写 index、8 MiB index cache。应用按需配置更严格的 `AssetLimits`。构造时验证 Dist/SharedFS 总量；动态或可变资源请求逐个复验。重新构造 Handler 才刷新总库存/index。自定义 FS 必须像标准 embed.FS/DirFS 一样通过 `fs.ReadDirFile` 提供有界目录遍历。目录扫描和字节预算不是文件系统授权或运行时软链隔离。使用可信不可变 embed.FS、固定根 `os.OpenRoot(dir).FS()` 或操作员控制的不可变目录；可变 `os.DirFS` 可能跟随软链读到目录外。宿主负责插件身份授权，不暴露不可信写入者或上传目录。
- CORS 拒绝重复/冲突权限头及不允许的预检；普通不允许跨域请求仍进入应用，但无 CORS 许可。Bearer 提取拒绝重复凭据，不等于认证。HealthCheck 共享 deadline，缺失/重复/超时检查均失败，回调须遵守 context。
- 签名 Cursor 拒绝非规范编码，按 Unix 秒在过期时刻失效，绑定调用方提供的上下文；无签名 Cursor 不承担鉴权，外部长度须调用方限制；分页拒绝 offset+limit 溢出。
- `RunPeriodic` 每次调用前检查 context，`Wake` 关闭后仍按定时器运行。`TwoPhase` 重复发布当前指针时不会回收该对象。`Semaphore.Acquire` 在取消或监控进入危险水位时结束等待。
- `Quota.CgroupRoot` 限定祖先检查范围，构造 `Quota` 时请使用具名字段。`UsageBytes` 保留叶子用量，`AvailBytes` 取各层最小余量。默认监控的 `UsagePct` 取各层最高压力，自定义 `ReadOSUsed` 会替代层级采样。`Read*ZeroAlloc` 使用固定缓冲区解析，打开文件仍可能分配内存。
- ByteBudget 至 MaxInt64 饱和（TryAdd 溢出则拒绝）；Monitor 保证 warning/danger 阈值顺序并限制 hysteresis，使零使用量可恢复，cgroup 计数器使用严格十进制解析。TokenBucket 拒绝非有限或负 rate；合法零 rate 仅保留初始 burst。

### 有界对象查询与带围栏的写入

`objstore.Range{Scope: "tenant", Kind: "config", Limit: 10, KeysOnly: true}` 按解码后的 scope/kind/name 顺序返回匹配的键及 revision，不返回 payload、label、逻辑时间戳或 Lease ID。常规 `ListMeta` 保留完整元数据，`View` 固定同一 revision，`Watch`/`Follow` 拒绝投影或截断范围。`Apply` 在同一原子事务里支持带 Lease 创建/更新与 `CheckOnly` 前置条件；围栏拒绝或租约过期绝不部分修改对象。重试冲突前先检查 `objstore.IsFenceRejected(err)`：`*objstore.FenceError` 同时匹配 `objstore.ErrFenceRejected` 和 `objstore.ErrConflict`，不能持被拒绝的令牌重试。旧有 WAL 记录仍可读取。私有文件替换使用 `OpenPrivateRoot` 返回的根目录句柄及 `fsx.WriteFileAtomicAt`，检查 `Renamed` 与 `Durable`。

`file.OpenReadOnly` 固定打开时的快照，跨过 TTL 仍保留对象与租约 ID，要刷新需重新打开。`objstore.NewReadOnly(live)` 可见活库变化。普通 `Put` 和 `UpdateJSON` 会解除原租约绑定。要保留绑定，请携带读到的版本与租约 ID 调用 `PutWithLease`。观察流关闭后重新取得 `View` 再续订，游标是排他下界，也可领先当前版本。

`lifecycle.TwoPhase` 接管已发布实例。可重复发布当前指针，切换后回滚须新建实例。排空回调应响应取消。

### systemd 服务

`systemd.Render` 可跨平台渲染，路径须为规范的 Linux 绝对路径。时长须为非负整数微秒，零值省略相应指令。`Dirs` 独立选择状态、配置和日志目录，每项默认权限为 `0750`。默认对常驻服务应用 `DefaultHardening()`，对 `TypeOneShot` 省略沙箱指令。显式关闭时用 `HardeningDisabled`。定制时把 `HardeningMode` 设为 `HardeningCustom` 并提供非空 `Hardening`，只渲染所选选项。如需微调默认值，可先复制 `DefaultHardening()`。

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

Linux 上的 `Manager` 零值使用 `/etc/systemd/system`。`InstallRaw` 只接收可信的已渲染内容。所有 `UnitDir` 均在按名称操作前核对已加载的 `FragmentPath`。自定义目录先 link 并 reload，再启用；默认拒绝接管非本库管理的文件，显式接管须指定准确 `AdoptFragment`。写入或移除成功但 reload 失败时可单独调用 `Manager.Reload` 收尾。同一单元的变更须串行执行。`Install` 和 `Uninstall` 出错时也返回已完成的步骤，后续失败不会回滚写入。停止或禁用失败会保留文件，文件已不存在时卸载直接成功且 `Removed` 为假。`WriteStatus` 分别转发标准输出和错误输出。

服务进程导入 `github.com/fastabc/fastkit/systemd/daemon`，用 `NotifyReady`、`NotifyReloading`、`NotifyStopping` 和 `NotifyStatus` 上报状态。`NotifyRaw` 只发送可信协议字段。`WatchdogTimeout()` 返回完整超时。`stop := daemon.StartWatchdog(ctx, daemon.WatchdogOptions{Healthy: probe, OnError: report})` 每半个超时周期尝试发送心跳。探针须响应取消，返回假或超时会跳过本次心跳。发送失败会调用 `OnError`，下次继续尝试。回调串行执行，须及时返回，请从回调外调用 `stop()` 并等待退出。其他平台的通知和看门狗为空操作。`CredentialPath` 仅拼接 `CREDENTIALS_DIRECTORY` 与文件名；读取凭据时优先使用 `ReadCredential(name, maxBytes)`，统一经 `fsx.ReadProtectedFile`（`GroupReadable`、`OwnerCurrentUserOrRoot`）防范软链、FIFO、越界大小与异常权限。`ReadCredentialOrEnv` 仅在未设置凭据名时才读取环境变量；显式选择的凭据不可读或空白时直接报错。

## 快速示例

### 暴露应用指标（`observe`）

核心注册表导入 `github.com/fastabc/fastkit/observe`；仅需 Prometheus 暴露时再导入 `github.com/fastabc/fastkit/observe/prom`，W3C 传播由独立 `observe/trace` 提供，不引入 OTel SDK。启动时注册一次指标序列，之后每完成一个任务调用一次 `done.Inc()`。标签只使用队列名等数量有限的值，不要使用任务 ID 或用户输入。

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

将处理器挂在私有管理端口，而非公开业务路由。监听地址、访问控制和关闭顺序由宿主管理；同机抓取可绑定回环地址（如 `127.0.0.1:9464`）。包不会自动创建全局注册表、监听端口或启动后台导出任务。

Prometheus 可以直接抓取 `/metrics`。如使用同一网络命名空间内的 [OpenTelemetry Collector](https://opentelemetry.io/docs/collector/configuration/)，将其 `prometheus` 接收器的抓取目标设为 `127.0.0.1:9464`，并在 metrics pipeline 中启用该接收器。后续转发由 Collector 负责；直接推送 OTLP/HTTP 指标或使用链路追踪时，显式引入 [`observe/otel`](observe/otel/README.zh.md)；根包不引入 OTel SDK。

### 热加载已签发的证书（`tlsstore`）

适用于已有其他进程签发证书的宿主。传入运维方控制的绝对目录，内含 `current/fullchain.pem` 和 `current/privkey.pem`；`current` 可链接到**同一目录内**的不可变版本目录。私有 CA 请传入 `roots`，使用系统信任库则传 `nil`。示例需导入 `context`、`crypto/tls`、`crypto/x509`、`path/filepath` 和 `github.com/fastabc/fastkit/tlsstore`。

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

将返回的配置交给 TLS 监听器。首次加载同步校验；此后默认每 10 分钟轮询，可通过 `Interval` 覆盖。新证书无效时保留旧证书，但不会在已验证的证书路径过期后继续提供它。监听器排空后调用返回的 stop 函数。这里是本地 PEM 热加载，**不会自动续签，也不负责 HTTP 授权**。

### 安全配置读取与严格输入

```go
raw, err := fsx.ReadProtectedFile(configPath, fsx.ReadPolicy{ // 规范绝对路径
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
// 宿主须另行判断 origin.Canonical 和请求 Host 的授权关系。
```

### 版本目录发布与守卫式切换

```go
root, err := os.OpenRoot(trustedDir) // trustedDir 与 versions/ 已建立
if err != nil { return err }
defer root.Close()
lock, err := fsx.AcquireDirLockAt(root)
if err != nil { return err }
defer lock.Release()
err = fsx.StageDir(root, "versions/v1", []fsx.StagedFileSpec{
    {Name: "config", Data: payload, Perm: 0600},
})
if err != nil { return err }
result, err := fsx.PromoteLink(root, "current", "versions/v1", "") // 预期不存在
// result.Renamed 成立时，即使 fsync 失败也应锁内回读。
```


### 严格规则集解析与零分配匹配

```go
rs, rep, err := ruleset.Parse(reader, ruleset.FormatAuto, ruleset.ParseOptions{
    Strict:        true,
    AllowKeywords: false, // 含关键词的规则将触发错误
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
    // 命中主机规则
}
```

### SSRF 安全外呼 HTTP 客户端

```go
client := ssrf.NewHTTPClient(ssrf.Policy{
    Timeout:      10 * time.Second,
    AllowedPorts: []string{"443"},
    MaxRedirects: 0, // 默认阻断全部 30x 重定向
    NetworkStack: ssrf.StackAuto,
})
resp, err := client.Get("https://api.example.com/v1/status")
```

### 可分级持久化的原子写文件

```go
res, err := fsx.WriteFileAtomicWithOptions(path, data, fsx.WriteOptions{
    Perm:     0o600,
    SyncFile: true,
    SyncDir:  true,
})
if err != nil {
    // res.Renamed 为 true 时新文件已可见，父目录同步未完成。
    // 非 Unix 平台可用 errors.Is(err, errors.ErrUnsupported) 判断不支持目录同步。
    return fmt.Errorf("write failed (renamed=%v): %w", res.Renamed, err)
}
```

### 版本化 AES-256-GCM 密封盒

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

### 内存自动调优（按需启用跨平台探针）

```go
// 在 macOS/iOS/BSD/Windows 或需要 Linux sysinfo/statfs 回退时显式调用：
// sysprobe.Enable()

result := automem.AutoTune(automem.WithSystemRatio(0))
_ = result
```

iOS 探针只报告系统内存。扩展进程已知自身预算时，可改用宿主提供的字节数。

```go
result := automem.AutoTune(automem.WithProvider(func() automem.Quota {
    return automem.Quota{Source: automem.SourceJetsam, LimitBytes: budgetBytes}
}))
_ = result
```

## 开发与验证

```bash
# 仅对根模块执行 vet 与竞态测试
make test-root

# 对根模块及全部子模块执行 vet 与竞态测试
make test-all

# 运行基准测试（含内存分配统计）/ 校验热路径零分配守卫
make bench
make bench-guard

# 检查格式、精确依赖边界、宿主纯净度、Markdown 链接、go.mod 整洁度与工具回归测试
make check

# 对全部模块运行固定版本的 golangci-lint 与 govulncheck
make lint
make vulnerabilities

# 检查根与可选模块的精确依赖
make check-root-deps check-submodule-deps

# 五目标编译库与测试制品（并非异平台运行测试）
make check-platforms

# 用精确最低 Go 版本执行根模块发布验收。
make release-check GO="$GO125" API_GO="$PROJECT_GO" FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.5.0 BASE=v0.4.0 RELEASE_SHA="$(git rev-parse HEAD)"
```

[v0.5.0](CHANGELOG.md#v050) 包含根 SDK 和五个独立版本的可选 SDK。只需安装实际使用的模块；升级根不会安装或升级适配器。标签按依赖顺序发布，先根后子模块。

详见[模块发布验收](docs/releasing.zh.md)与[仓库工具说明](tools/README.md)，包括 Go 1.25 最低基线、独立消费者、CI 门禁和嵌套标签。

## 许可证

[MIT](LICENSE)
