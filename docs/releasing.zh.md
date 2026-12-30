# FastKit 发版验收

[English](releasing.md) · [工具说明](../tools/README.md) · [模块策略](../tools/release-policy.json) · [变更记录](../CHANGELOG.md)

FastKit 仅发布 Go SDK，没有 CLI、容器镜像或二进制制品。[CI](../.github/workflows/ci.yml) 只验收，不发版。v0.3.7 五个 SDK 模块分三阶段发布，标签均不可变：

| 模块 | Go 下限 | 目标与基线 |
| --- | --- | --- |
| 根模块 | 1.25.0 | `v0.3.7`，比较已推送、不可变的 `v0.3.6`。保持零外部依赖。 |
| `geo` | 1.26.0 | 首个标签 `geo/v0.3.7`；无历史公开 API 基线。 |
| `objstore/bbolt` | 1.26.0 | `objstore/bbolt/v0.3.7` 对比 `objstore/bbolt/v0.3.5`；驱动未发 v0.3.6。 |
| `automem/sysprobe`、`objstore/etcd` | 1.26.0 | 各自发布 v0.3.7，历史 API 基线为对应 v0.3.5。 |

上表及下方命令记录已经完成的 v0.3.7 批次。新增 `observe/otel` 不属于该批次，
需要含新 `observe` API 的待发布根 v0.3.8；当前不假定存在标签或根校验和。
源码验收使用临时 modfile/workspace，不污染清单。后续正式发布时先验收真正发布的根模块，
再固定子模块的真实根版本及两条校验和、进行 pinned vet/race/tidy，最后使用精确 Go 下限
严格验收 `observe/otel` 的独立消费者。首次发布建立 API 基线，不把临时源码绑定或跳过
的 API 比较视为正式发布证据。

## 冻结前

将 `GO125`、`GO126` 设为精确下限版本的可执行文件。PATH 使用项目工具链、etcd 和 FastRelease v0.1.5。冻结前核对两份 README、变更记录、策略、清单及校验和。正式根模块可验收前，可选模块维持公开的根依赖，不提前写入未来版本的校验和。

```sh
export GOWORK=off GOTOOLCHAIN=local
unset FASTKIT_ETCD_ENDPOINTS
make GO="$GO125" test-root
make GO="$GO126" test-submodules
FASTKIT_ROOT_MODE=pinned make GO="$GO126" test-submodules
make test-all check-platforms check tools-check lint bench-guard vulnerabilities
```

`make bench` 只覆盖根模块。Geo 同类模块对比须在同机、同 Go 版本下使用相同的文件内容、筛选条件、命中/未命中样本和大小写分布。分开比较载入、稳态查询及前缀缓存冷/热路径，每项至少十个样本，记录 `ns/op`、`B/op`、`allocs/op`、数据版本及 Go 版本。只跑下方 FastKit 的基准不能证明与其它同类模块性能等价。

```sh
"$GO126" -C geo test -mod=readonly -run '^$' -bench . -benchmem -count=10 .
"$GO126" -C objstore/bbolt test -mod=readonly -run '^$' -bench 'Benchmark(LiveLeases|ConcurrentPut|WatchHub)$' -benchmem -count=10 .
```

## 1. 根 SDK

FastRelease 使用已提交源码。核对工作区干净、候选签名、远端标签空位、精确 SHA 的 CI 及独立消费者结果。`BASE=none` 只是跳过，不等于 API 验收通过。

```sh
make api-check BASE=v0.3.6 API_VERSION=v0.3.7 API_TARGET=. API_PREFETCH=1
make fastrelease-plan fastrelease-status FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.7
GOPROXY=off make GO="$GO125" release-check FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.7 RELEASE_CHECK=1
```

推送获授权的根签名标签后，运行 `make GO="$GO125" fastrelease-verify FASTRELEASE_TARGET=. VERSION=v0.3.7`，核对标签实际 SHA、公共代理、SumDB 和直连来源校验和。不得移动 v0.3.6 或任何已有标签，也不因代理延迟关闭校验和。

## 2. 可选 SDK：Geo/bbolt，然后 sysprobe/etcd

根模块公开验证通过后，按批次在尚未发布的可选模块固定真实根 v0.3.7 及其校验和，生成新的签名提交，核查该 SHA 的 CI。先 Geo/bbolt，再 sysprobe/etcd；已发布模块不重新打标签。源码联测或本地替换不能替代正式依赖的验收。Geo 首发建立 API 基线：必须通过严格依赖检查、编译与 race 测试，且独立消费者要跑 GeoIP/GeoSite 的命中与未命中测试。不能虚构老版本或把跳过的比较算作兼容。bbolt、sysprobe、etcd 历史 API 用项目 Go 比较，候选消费者使用模块最低 Go 版本。

```sh
for sdk in objstore/bbolt automem/sysprobe objstore/etcd; do
    make api-check BASE=v0.3.5 API_VERSION=v0.3.7 API_TARGET="$sdk" API_PREFETCH=1 || exit 1
done
export GO="$GO126" FASTKIT_ROOT_MODE=pinned FASTRELEASE_VERSION=v0.3.7
make test-submodules
evidence_dir="$(mktemp -d)"
for sdk in geo objstore/bbolt automem/sysprobe objstore/etcd; do
    export FASTRELEASE_TARGET="$sdk" FASTRELEASE_EVIDENCE="$evidence_dir/${sdk##*/}.json"
    make fastrelease-plan fastrelease-status
    receipt="$evidence_dir/${sdk##*/}.receipt.json"
    make -s fastrelease-prefetch > "$receipt" || exit 1
    FASTRELEASE_EVIDENCE_SHA256="$(jq -er '.evidence_sha256' "$receipt")" || exit 1
    export FASTRELEASE_EVIDENCE_SHA256
    GOPROXY=off make release-check RELEASE_CHECK=1 || exit 1
done
```

获授权并分别推送签名标签之后，再逐个验证真实消费者。分阶段发布的根标签与后续模块标签位于不同提交；FastRelease v0.1.5 的已发布验证不能复用绑定同一提交闭包的候选补充证据。正常 published verify 仍核对真实 Proxy、SumDB、直连来源、已提交校验和及独立消费者：

```sh
for sdk in geo objstore/bbolt automem/sysprobe objstore/etcd; do
    unset FASTRELEASE_EVIDENCE FASTRELEASE_EVIDENCE_SHA256
    make GO="$GO126" fastrelease-verify FASTRELEASE_TAG="$sdk/v0.3.7" || exit 1
done
```

逐模块保留标签、实际提交 SHA、CI、预取摘要和消费结果。GitHub Release 标题仅为 **v0.3.7**，仅列已验收模块，无 CLI 资产。已有驱动标签和历史 Release 保持不变。
