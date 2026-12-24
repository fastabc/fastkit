# FastKit

[English](README.md)

FastKit 是一个轻量级 Go 基础设施库，提供域名/IP 匹配、可分级持久化的文件原子操作、有界 I/O 与缓冲池、并发控制、生命周期编排、内存治理、SSRF 安全外呼、版本化信封加密、严格 HTTP 基础设施以及嵌入式 SPA 托管等通用原语。

## 设计保证

- **根模块绝对零第三方依赖**：`github.com/fastabc/fastkit` 固定 `go 1.25.0` 基线，仅使用 Go 标准库——根 `go.mod` 不包含任何 `require`（连 `golang.org/x/sys` 也不进入根模块）。
- **系统调用依赖隔离**：需要 `golang.org/x/sys` 的跨平台内存探针被隔离在独立可选子模块 `automem/sysprobe` 中，通过 `sysprobe.Enable()` 显式注册，无 `init()` 副作用。
- **热路径零分配**：`domainmatch`、`ruleset` 与 `netx.TrustedProxyMatcher` 的规范化查询路径均保持 `0 allocs/op`。
- **显式持久化与默认 fail-closed**：原子写显式区分无 `fsync` 与 `SyncFile`/`SyncDir` 保证；JSON、CORS、SSRF 与规则集解析器默认拒绝未知字段、不安全组合与方向混用。

## 环境要求与安装

- Go `1.25.0` 及以上

```bash
go get github.com/fastabc/fastkit
```

可选子模块（仅在需要 `darwin`/`ios`/`bsd`/`windows` 平台内存探测或 Linux `sysinfo`/`statfs` 回退时引入）：

```bash
go get github.com/fastabc/fastkit/automem/sysprobe
```

## 包一览

### 主模块（`github.com/fastabc/fastkit`）

| 包 | 职责说明 |
| --- | --- |
| `domainmatch` | GC `noscan` 无指针 `FlatSuffixIndex`、构建期 `SuffixMap[V]`、紧凑 ASCII Aho-Corasick `ACMatcher`、带容量/长度溢出校验的 `TryFreeze*` 以及 RFC 6125 单级通配符匹配与 authority 解析（`StripAuthority`、`MatchWildcard*`、`ValidatePattern`）。 |
| `ruleset` | 不可变 `HostSet`、区间合并 `IPSet`（保留 `<96` 位 IPv4-mapped IPv6 语义）及 `Matcher` 编译；支持严格校验的 canonical JSON、Clash 行式文本及 sing-box JSON 子集导入（不包含 `.mrs`/`.srs` 二进制解码）。 |
| `fsx` | 显式 `WriteOptions{Perm, SyncFile, SyncDir}` 与 `WriteResult{Renamed}` 分级原子写、两段式 `StageFileAtomic`、跨平台排他锁（`AcquireLock`、`AcquireDirLock`、`AcquireLockContext`，Windows 使用纯 stdlib `kernel32.dll` `LockFileEx`）以及基于 `os.OpenRoot` 的防逃逸 `Roots.OpenRoot` / `ReadFileWithin`。 |
| `iox` | 有界全量读取 `ReadAllMax` 与容量封顶池（`BufferPool`、`BytesPool`、4 档 `TieredBytesPool`）。 |
| `syncx` | 双抖动模式 `Backoff`（`JitterHalf` / `JitterPlusHalf`、`ResetIfHealthy`）、支持 `MaxLag`/`SwapHint` 的按 key 事件合并 `Coalescer`、`context` 感知 `Gate`、支持等待者独立取消的泛型 `Singleflight[K, V]`、动态 `TokenBucket` 与 250 ms 粗粒度时钟 `CoarseNowNano`。 |
| `lifecycle` | `SignalContext`、幂等阶段追踪 `Shutdown`、两阶段原子热切 `TwoPhase[T]`、`PreparedChange` 及 panic 安全周期循环 `RunPeriodic`。 |
| `automem` | 纯 stdlib 的 Linux cgroup v1/v2 与 `/proc` 内存配额探测、`GOMEMLIMIT`/`GOGC` `AutoTune`、`ByteBudget`、无锁压力闸门 `Gate`、`Semaphore`、三态水位 `Monitor` 以及 `PlatformProber` 注册点。 |
| `netx` | IP/CIDR 解析（`ParsePrefixOrAddr` 保留 `<96` 位映射 IPv6）、`CoalescePrefixes` 超网合并、`IsLoopbackBind`/`IsPrivateBind`/`ParseRemoteAddr`、最多 16 层的 `UnwrapTCPConn`/`CloseWrite`、socket 缓冲区辅助以及 0 分配、8 KiB 预算的 `TrustedProxyMatcher`。 |
| `netx/ssrf` | 零信任外呼 `ValidateAddr`/`ValidateURL`（严格 `DenyCIDRs > AllowCIDRs > BuiltinDefaultDeny`、NAT64 递归解包、阻断 6to4/Teredo/zone ID）、双记录 fail-closed 与 RFC 8305 Happy Eyeballs 的 `SafeDialer`，以及禁代理、默认阻断重定向的 HTTP `Transport`/`Client`。 |
| `cryptox` | 多 `keyID` 版本化 AES-256-GCM `SecretBox`（支持 `WithPrefix`、`WithLegacyRawAAD`、`AuthenticateKeyID`、`Close()` 密钥清零）、长度前缀域分离 `TokenRing`、`RandomID`/`RandomHex`、`ConstantTimeEqual` 与 `RedactSecret`。 |
| `httpx` | 严格 `DecodeJSON`/`DecodeOptionalJSON`（限长、`DisallowUnknownFields`、尾随 EOF 校验）、先序列化后写状态的 `WriteJSON`、`WithMaxBodyBytes`、fail-closed `WithCORS`（严禁 `*` 与 `AllowCredentials` 共存）、`WithSecurityHeaders`、`ExtractBearerToken`、被动内容 `ServeUntrusted` 与 `HealthHandler`。 |
| `httpx/sse` | `WriteJSON` 将压紧的 JSON、可选 ID 和事件名一次写成 UTF-8 SSE 帧，上限 1 MiB。刷新、鉴权与重放由调用方负责；写失败时停止发送。 |
| `httpx/spa` | 嵌入式 SPA 与静态资源托管器：支持 `.gz` 预压缩协商与透明流式解压、预计算 SHA-256 `ETag`/`304`、immutable 目录缓存、严格 API/静态后缀 `404` 隔离、`SharedFS` 叠加、`IndexRewriter`、`NewModuleBundleHandler` 与仅限回环目标的 `NewDevLoopbackProxy`。 |
| `pagex` | 泛型 `Page[T]`（`NewPage` 永不输出 `null`）、互斥查询参数校验 `ParseQuery`/`ParseValues` 与可选 HMAC 签名过期游标 `CursorCodec`。 |
| `buildinfo` | 统一的模块版本、VCS revision 与 Go pseudo-version 元数据解析器（`Resolve`）。 |
| `errx` | 隐藏底层敏感文本且保留 `errors.Is`/`As` 的 `SafeError`，以及省略 panic 值的 `RecoverPanic` 调用栈首帧捕获。 |

### 可选独立子模块

| 子模块 | 依赖 | 职责说明 |
| --- | --- | --- |
| `automem/sysprobe` | `fastkit v0.1.0-alpha.1`、`golang.org/x/sys` | 通过 `sysprobe.Enable()` 显式注册 `darwin`、`ios`（系统内存）、BSD（`freebsd`/`openbsd`/`netbsd`/`dragonfly`）、`windows`（Job Object / `GlobalMemoryStatusEx`）以及 Linux `sysinfo`/`statfs` 回退探针。 |

## 调用约定

- `FormatAuto` 遇到以 `{` 开头的无效 JSON 会报错，识别 Clash 时会检查后续指令。所有格式的关键词都需显式启用，默认上限为 256。非严格模式会整条跳过无效的 sing-box 规则。
- `NewHTTPClient` 每次发送前都会校验 URL，包括首跳和复用连接。请通过 `client.CloseIdleConnections()` 释放空闲连接，避免将 `client.Transport` 断言为 `*http.Transport`。单独使用 `NewTransport` 时需自行逐次调用 `ValidateURL`。NAT64 外层和内嵌地址均受拒绝列表约束。
- 裸 IPv6 地址按完整主机处理，带端口时请写成 `[地址]:端口`。可信代理的 IPv4 映射前缀在掩码长度至少为 96 位时按 IPv4 匹配。预压缩资源的 gzip 和原文使用不同的强 ETag。
- 受信目录被替换后需要重新创建 `Roots`。`Roots.OpenRoot` 会核对目录身份。Unix 上 `ReadFileWithin` 会直接拒绝没有写入方的 FIFO。
- `RunPeriodic` 的 `Wake` 关闭后仍按定时器运行。`TwoPhase` 重复发布当前指针时不会回收该对象。`Semaphore.Acquire` 在取消或监控进入危险水位时结束等待。
- `Quota.CgroupRoot` 限定祖先检查范围，构造 `Quota` 时请使用具名字段。`UsageBytes` 保留叶子用量，`AvailBytes` 取各层最小余量。默认监控的 `UsagePct` 取各层最高压力，自定义 `ReadOSUsed` 会替代层级采样。`Read*ZeroAlloc` 使用固定缓冲区解析，打开文件仍可能分配内存。

## 快速示例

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

# 运行基准测试（含内存分配统计）
make bench

# 检查根模块零第三方依赖
make check-root-deps
```

## 许可证

[MIT](LICENSE)
