# `github.com/fastabc/fastkit/geo`

[English](README.md) · [FastKit](../README.zh.md)

独立可选的 Go `1.26.0+` 子模块，统一提供不可变的 IP 归属地/ASN（**MaxMind MMDB v2** + **V2Ray/Mihomo `GeoIP.dat`**）与域名分类（**V2Ray/Mihomo `GeoSite.dat`**）能力，内置共享 `Seek` 跳读流式解析器、30s 启动期前缀缓存、无锁 `atomic.Pointer` 热重载以及 SSRF 安全的低内存流式更新器。

## 设计保证

- **零 `mmap` / 防 `SIGBUS`**：数据库统一加载为不可变内存结构（MMDB v2 为私有 `[]byte`，`GeoIP.dat` 为 `bart.Table`，`GeoSite.dat` 为 string arena + `domainmatch.ACMatcher` + 合并正则）。磁盘原子替换甚至误原地覆盖均不会导致 `SIGBUS`。
- **双底层格式 + 双内存/查询特性**：
  - **全库全球查询**（`.mmdb`）：纯 Go MMDB v2 读取器，支持 24/28/32-bit 树、IPv4/IPv6、指针压缩、MaxMind 标准嵌套 City/Country/Subdivisions/ASN schema 以及扁平字段。
  - **低内存按标签流式提取**（`GeoIP.dat` / `GeoSite.dat`）：共享 `Seek` 跳读流式扫描器，在传入 `WithWantedCodes` / `wantedTags` 时跳过无关分组（`bart.Table` 实测 `LookupCountry`/`MatchCode` 均 `0 allocs/op`，`Prefixes()` 不保留重复切片；`SiteDB` 提供 `ForEachDomain`/`ForEachEntry` 无中间切片枚举；`CategoryMeta` 与 `Entry` 返回独立的正则对象）。
  - **启动期短 TTL 缓存**：`CNPrefixes`、`CountryPrefixes` 与 `ClearPrefixCache` 复用 `netx.CoalescePrefixes`，在启动阶段 30 秒内跨模块共享合并后的 CIDR。
- **依赖严格隔离**：仅依赖 `github.com/fastabc/fastkit` 与无传递依赖的 `github.com/gaissmai/bart`，保持 FastKit 根模块 Go `1.25.0` 零外部依赖。
- **fail-closed 更新与 LKG 回退**：默认经 `netx/ssrf` 外呼（最多 5 次逐跳校验重定向），密钥文件经 `fsx.ReadProtectedFile` 读取；支持 `ETag`/`If-Modified-Since`（`304 Not Modified`）、`ProbeURLSize`（HEAD / jsDelivr 弱 ETag 长度解码）、O(1) 内存流式 `.dat` 校验与原子落盘、可选 `FallbackToLite` 及限额解包原始/`.gz`/`.tar.gz`。

查询客户端地址时使用 `geo.LookupPublicRemote(raw, city, asn)`：只接受单个公网 IP 或带数字端口的地址，不解析代理链；返回位置、ASN 和是否命中。仅在未配置独立 ASN 源时回退到 City 库，独立源未命中不回退。条件更新会核对校验记录、磁盘文件和内存快照；普通 304 不推进重载时间，重新激活恢复的文件才推进。

## 安装

```bash
go get github.com/fastabc/fastkit/geo@v0.5.0
```

## 快速上手

### 1. 直接读取（MMDB 城市库、低内存 `GeoIP.dat` 与 `GeoSite.dat`）

```go
// MMDB 全球城市反查（无 mmap）
db, err := geo.OpenFile("/var/lib/geo/GeoLite2-City.mmdb")
if err != nil {
    return err
}
loc := db.LookupLocation(netip.MustParseAddr("8.8.8.8"))

// 低内存 GeoIP.dat：经 Seek 跳过无关标签
ipDB, err := geo.LoadGeoIPFile("/var/lib/geo/geoip.dat", "CN", "PRIVATE")
if err != nil {
    return err
}
isCN := ipDB.MatchCode(netip.MustParseAddr("114.114.114.114"), "CN")
cnCIDRs := ipDB.Prefixes("CN")

// 构建路由表时，单次扫描即可得到按标签合并的 CIDR
groups, err := geo.LoadGeoIPPrefixes("/var/lib/geo/geoip.dat", "cn", "jp")
if err != nil {
    return err
}
jpCIDRs := groups["JP"]

// 30s 启动期共享缓存（模块加载完毕后可主动 ClearPrefixCache 释放）
cn, err := geo.CNPrefixes("/var/lib/geo/geoip.dat")
if err != nil {
    return err
}
defer geo.ClearPrefixCache()

// 低内存 GeoSite.dat：经 Seek 跳过无关域名分类
siteDB, err := geo.LoadSiteFile("/var/lib/geo/geosite.dat", "cn", "openai")
if err != nil {
    return err
}
hit := siteDB.Match("www.example.cn", "cn")
```

`LoadGeoIPPrefixes` 按标签合并重叠、相邻的 CIDR，返回的 map 和切片归调用方所有。它不建查询表，也不写入启动缓存。省略标签时读取全部分组，缺失的标签不会出现在结果中。需要枚举查询表中的原始前缀时用 `DB.Prefixes`。单个标签可用 `CountryPrefixes` 共享缓存，每次返回独立副本。

宿主若只需要重复判断 GeoIP.dat 标签成员关系，可使用
`geo.OpenFile(path, geo.WithFormat(geo.FormatGeoIPDat), geo.WithWantedCodes("CN", "JP"), geo.WithMembershipOnly())`。
该模式不构建全局国家索引；`MatchCode`、`Codes` 和 `Prefixes` 语义不变，`LookupCountry` 与 `LookupLocation` 返回空值。
此选项不影响 MMDB，也不改变默认国家查询。仅需 CIDR 列表时优先使用 `LoadGeoIPPrefixes`。

两个文件流式接口均向回调传递大写标签，`SiteDB.Categories` 返回小写标签。合并两者的结果时应统一键名。`StreamGeoSiteFile` 会去掉值两端的 ASCII 空白并保留原大小写。回调结束后仍要使用的字节切片需要复制。若能从分组开头确认标签未被选中，文件读取器可以跳过超过 64 MiB 的分组。实际载入的单组仍受 64 MiB 限制。

MMDB 文件按已打开描述符的大小一次分配快照，读取期间文件缩短或增长会被拒绝；元数据数值严格检查取值范围。GeoSite 保留正则源码语义，使用规范化主机名匹配，返回的正则对象不会修改已发布快照。`ParseClientIP` 与 `IsNonPublicAddr` 仅用于归属地查询，不用于可信代理或网络授权。

独立更新器在替换文件前检查内部 CIDR 或域名记录。省略 protobuf 掩码时，仅全零 IPv4 或 IPv6 地址解释为默认路由。映射 IPv4 的前缀长度至少为 96 位。无法识别的域名类型和损坏的 protobuf 记录会返回错误。对于 Go RE2 不支持的单条正则，匹配器跳过该条而不丢弃整个分类；流式调用方收到原始正则文本。下载校验检查记录编码与类型，不承诺 RE2 语法可编译。正向 CIDR API 不支持反向 `reverse_match` 分组，选中时返回 `ErrUnsupportedFormat`；按标签加载可跳过未选分组，但更新器在替换前会验证全库。

### 2. 模式 A：监听本地文件热重载

```go
p, err := geo.NewProvider(geo.ProviderConfig{
    Path:           "/var/lib/geo/GeoLite2-City.mmdb",
    ReloadInterval: 5 * time.Minute,
})
if err != nil {
    return err
}
defer p.Close()

go p.Run(ctx) // 轮询 (modTime, size, inode)，原子切换快照
```

缓存与 Provider 快照使用已打开文件描述符的文件身份，包括 Windows；不同文件原子替换后即使大小、mtime 不变，也会失效旧快照。`Close` 会停止后台 `Run` 并取消进行中的更新；旧的不可变快照仍可查询，注入的 HTTP client 仍由调用方管理。

### 3. 模式 B：内置定时自动更新（服务端与低内存主机通用）

```go
// Provider 自动更新（支持 DB-IP City Lite、MaxMind、P3TERX、MetaCubeX、Loyalsoldier 或自定义 URL）
p, err := geo.NewProvider(geo.ProviderConfig{
    Path:                "/var/lib/geo/dbip-city-lite.mmdb",
    AllowMissingInitial: true,
    ReloadInterval:      5 * time.Minute,
    Update: &geo.UpdateConfig{
        Source:   geo.SourceDBIPCityLite,
        Interval: 7 * 24 * time.Hour,
    },
})
if err != nil {
    return err
}
defer p.Close()
go p.Run(ctx)

// 独立 O(1) 内存流式更新器（适用于路由器/低内存设备更新 GeoIP.dat / GeoSite.dat）
// 如需绑定特定 socket 保护（如防 TUN 回环），可传入带 DialControl 的自定义 *http.Client。
u := geo.NewUpdater(nil)
_, _ = u.UpdateGeoIPFile(ctx, "/var/lib/geo/geoip.dat", 64<<20, geo.DefaultMetaCubeXGeoIPFullURLs, true)
_, _ = u.UpdateGeoSiteFile(ctx, "/var/lib/geo/geosite.dat", 64<<20, geo.DefaultMetaCubeXGeoSiteFullURLs, true)
```

若 Provider 正在执行另一项更新或重载，排队的调用可在上下文取消后直接返回，无需等待持有者结束。

仅当本地文件仍与校验器匹配时接受 304：只推进 `LastUpdate`，不推进 `LastReload`。每个镜像（含 Lite fallback）都遵守 `MaxBytes` 与 Provider `MaxFileBytes`；tar.gz 限制整个解压流，替换前验证 gzip 完整性。注册预设才自动扩展同版镜像；自定义或固定版本 URL 不会静默切换发布方或版本。内建日志与错误不暴露含凭据的 URL 路径和查询参数；调用方也不要原样记录 `UpdateResult.UsedURL`。`errors.Is` / `errors.As` 仍可识别底层原因；显式展开后的传输错误可能带有原始签名 URL，不可原样写入日志。

## 常用数据源清单（已内置预设）

所有预设常量与镜像链均导出于 [`presets.go`](presets.go)（`Source*`、`Default*URLs`、`SupportedSources()`、`IsSupportedSource()`、`IsSupportedGeoIPSource()`、`PresetURLs()`、`DetectDatEdition()`、`ResolveGeoIPDatURLs()`、`ResolveGeoSiteDatURLs()`）。

### 城市级 MMDB（Country / Region / City）

| 预设名 | 格式 | 仓库 / 来源 | 鉴权与协议 | 说明 |
| --- | --- | --- | --- | --- |
| `dbip-city-lite`（`SourceDBIPCityLite`） | `.mmdb.gz` | [DB-IP City Lite](https://db-ip.com/db/download/ip-to-city-lite) | **免 Key** · CC BY 4.0（需署名 `db-ip.com`） | 每月 1 日（`YYYY-MM`）；404 时自动回退上月 |
| `maxmind-city`（`SourceMaxMindCity`） | `.tar.gz` | [MaxMind GeoLite2-City](https://dev.maxmind.com/geoip/geolite2-free-geolocation-data) | 免费 Account ID + License Key · GeoLite2 EULA | 每周两次；生产精度首选 |
| `p3terx-city`（`SourceP3TERXCity`） | `.mmdb` | [`P3TERX/GeoLite.mmdb`](https://github.com/P3TERX/GeoLite.mmdb) | 免 Key 社区镜像 | 约每 3 天（`GeoLite2-City.mmdb`，~48 MB） |

### 国家级与 ASN MMDB

| 预设名 | 格式 | 仓库 / 来源 | 鉴权与协议 | 说明 |
| --- | --- | --- | --- | --- |
| `dbip-asn-lite`（`SourceDBIPASNLite`） | `.mmdb.gz` | [DB-IP ASN Lite](https://db-ip.com/db/download/ip-to-asn-lite) | **免 Key** · CC BY 4.0（需署名 `db-ip.com`） | 每月 1 日（`YYYY-MM`）；404 时自动回退上月 |
| `maxmind-country` / `maxmind-asn` | `.tar.gz` | [MaxMind GeoLite2](https://dev.maxmind.com/geoip/geolite2-free-geolocation-data) | 免费 Account ID + License Key · GeoLite2 EULA | 官方国家 / ASN 库 |
| `metacubex-country-mmdb` / `metacubex-country-lite-mmdb` | `.mmdb` | [`MetaCubeX/meta-rules-dat`](https://github.com/MetaCubeX/meta-rules-dat) | 免 Key · CDN 多镜像链 | `country.mmdb`（~7 MB）/ `country-lite.mmdb`（~0.4 MB） |
| `metacubex-asn-mmdb` | `.mmdb` | [`MetaCubeX/meta-rules-dat`](https://github.com/MetaCubeX/meta-rules-dat) | 免 Key · CDN 多镜像链 | `GeoLite2-ASN.mmdb`（~8.7 MB） |
| `loyalsoldier-mmdb` | `.mmdb` | [`Loyalsoldier/geoip`](https://github.com/Loyalsoldier/geoip) | 免 Key · CDN 多镜像链 | `Country.mmdb`（~7 MB）；另提供 `Country-only-cn-private.mmdb`（经 `url`） |
| `p3terx-country` / `p3terx-asn` | `.mmdb` | [`P3TERX/GeoLite.mmdb`](https://github.com/P3TERX/GeoLite.mmdb) | 免 Key 社区镜像 | `GeoLite2-Country.mmdb`（~3.3 MB）/ `GeoLite2-ASN.mmdb`（~8.7 MB） |
| 自定义 `url` | `.mmdb` | [`Dreamacro/maxmind-geoip`](https://github.com/Dreamacro/maxmind-geoip) | 免 Key | `Country.mmdb`（~3.2 MB） |
| 仅参考（Git LFS） | `.mmdb` | [`iplocate/ip-address-databases`](https://github.com/iplocate/ip-address-databases) | CC BY-SA 4.0（需署名） | 仅含 Country 与 ASN（不含 City），仓库文件为 Git LFS 指针 |

### V2Ray / Mihomo `GeoIP.dat` 与 `GeoSite.dat`

| 预设名 | 产物 | 仓库 | 说明 |
| --- | --- | --- | --- |
| `metacubex-lite`（`SourceMetaCubeXLite`） | `geoip-lite.dat`（~0.2 MB） | [`MetaCubeX/meta-rules-dat`](https://github.com/MetaCubeX/meta-rules-dat) | 极简体积，`FallbackToLite` 默认回退源 |
| `metacubex-full`（`SourceMetaCubeXFull`） | `geoip.dat`（~16 MB） | [`MetaCubeX/meta-rules-dat`](https://github.com/MetaCubeX/meta-rules-dat) | 完整国家与分类标签 |
| `loyalsoldier`（`SourceLoyalsoldier`） | `geoip.dat`（~16 MB） | [`Loyalsoldier/v2ray-rules-dat`](https://github.com/Loyalsoldier/v2ray-rules-dat) | 社区常用完整版 |
| `loyalsoldier-cn-private` | `geoip-only-cn-private.dat`（~0.3 MB） | [`Loyalsoldier/geoip`](https://github.com/Loyalsoldier/geoip) | 精简 `CN` + `PRIVATE` 子集 |
| `metacubex-geosite-lite`（`SourceMetaCubeXSiteLite`） | `geosite-lite.dat` | [`MetaCubeX/meta-rules-dat`](https://github.com/MetaCubeX/meta-rules-dat) | 精简域名分类，`GeoSite` 默认回退源 |
| `metacubex-geosite-full`（`SourceMetaCubeXSiteFull`） | `geosite.dat` | [`MetaCubeX/meta-rules-dat`](https://github.com/MetaCubeX/meta-rules-dat) | 完整域名分类 |
| `loyalsoldier-geosite`（`SourceLoyalsoldierSite`） | `geosite.dat` | [`Loyalsoldier/v2ray-rules-dat`](https://github.com/Loyalsoldier/v2ray-rules-dat) | 社区完整版 `GeoSite.dat` |

GitHub 托管预设统一按 `https://testingcf.jsdelivr.net/gh/...` → `https://cdn.jsdelivr.net/gh/...` → GitHub Release 直链顺序回退。`sapics/ip-location-db` 的 City MMDB 将 IPv4/IPv6 拆分且为扁平字段，建议优先选用双栈合一的 `dbip-city-lite`、`maxmind-city` 或 `p3terx-city`。
