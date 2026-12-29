# FastKit 发版验收

[English](releasing.md) · [工具说明](../tools/README.md) · [模块策略](../tools/release-policy.json) · [候选变更](../CHANGELOG.md)

根 SDK 候选为 **v0.3.6**，比较基线为已发布的 v0.3.5。仅发布 Go 模块，无 CLI、容器镜像或二进制制品。[CI 工作流](../.github/workflows/ci.yml) 负责验证，每个标签和 Release 分别授权。

| 模块 | Go 下限 | 交付顺序 |
| --- | --- | --- |
| 根模块 | 1.25.0 | 先验收 `v0.3.6`。维持零外部依赖，沿用现有磁盘格式。 |
| `objstore/bbolt` | 1.26.0 | 根版本可真实消费后，再单独验收 `objstore/bbolt/v0.3.6`。提交顺序、订阅和物理只读修复随驱动交付。 |
| `automem/sysprobe` | 1.26.0 | 可继续使用 v0.3.5，显式选择新版根模块获取采样修复。新增 Linux 读取测试。 |
| `objstore/etcd` | 1.26.0 | 可继续使用 v0.3.5，保留服务端版本和租约行为。 |

从 v0.3.5 之前迁移时，围栏错误由 `ErrNotFenced`、`IsNotFenced` 改为 `ErrFenceRejected`、`IsFenceRejected`。围栏拒绝也匹配 `ErrConflict`，应优先识别并停止重试。etcd 适配器 v0.3.4 仍使用旧符号。

## 冻结前

一次核对两份 README、变更记录、发版说明、策略、清单和校验和。三个可选模块暂时保留已发布的根 v0.3.5。将 GO125、GO126 分别设为 Go 1.25.0、1.26.0 可执行文件的绝对路径。PATH 使用项目工具链和本机 etcd。交叉构建仅编译生产与测试代码，原生 Linux、macOS、Windows CI 需核对最终签名提交。

```sh
export GOWORK=off GOTOOLCHAIN=local
unset FASTKIT_ETCD_ENDPOINTS
make GO="$GO125" test-root
make GO="$GO126" test-submodules
FASTKIT_ROOT_MODE=pinned make GO="$GO126" test-submodules
make test-all check-platforms check tools-check lint bench-guard bench
make vulnerabilities
```

如需宣称性能提升，在同机、相同输入下至少采集十组对照样本。`make bench` 仅覆盖根模块，不会进入 bbolt。以下命令按驱动声明的根版本执行，分阶段更新根依赖后再跑一次：

```sh
"$GO126" -C objstore/bbolt test -mod=readonly -run '^$' -bench 'Benchmark(LiveLeases|ConcurrentPut|WatchHub)$' -benchmem -count=10 .
```

## 根模块冻结与发布

FastRelease v0.1.5 读取已提交源码。冻结后核对工作区、签名、远端标签空位和精确 SHA 的 CI。显式指定历史版本，默认 `BASE=none` 会跳过比较。根模块候选无需外部预取证据，历史 API 比较可单独预取。

```sh
make api-check BASE=v0.3.5 API_VERSION=v0.3.6 API_TARGET=. API_PREFETCH=1
make fastrelease-plan fastrelease-status FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.6
GOPROXY=off make GO="$GO125" release-check FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.6 RELEASE_CHECK=1
# 仅在获授权的根标签发布后执行
make GO="$GO125" fastrelease-verify FASTRELEASE_TARGET=. VERSION=v0.3.6
```

核对标签实际提交、公共代理、SumDB 和直连来源校验和。独立消费者通过并获授权后创建根 SDK Release，标题仅为 **v0.3.6**。只有 CLI Release 使用 `(CLI)` 后缀，本仓没有 CLI。已有标签不可移动。源码测试、状态预览与离线候选都不能证明已发布。

## 独立驱动

根版本验收后，仅在获授权的适配器内更新根依赖和真实校验和。使用已发布归档，保持分阶段策略，无需同提交校验和准备。源码联测不能替代正式驱动验收：新根依赖必须在无工作区、无本地替换的条件下通过测试。冻结新的签名提交，复核该 SHA 的 CI 和版本空位。以下以 bbolt 为例，先用项目工具链对比 API，再用可选模块最低版本验收。

```sh
make api-check BASE=v0.3.5 API_TARGET=objstore/bbolt API_VERSION=v0.3.6 API_PREFETCH=1
export FASTKIT_ROOT_MODE=pinned GO="$GO126"
export FASTRELEASE_TARGET=objstore/bbolt FASTRELEASE_VERSION=v0.3.6
make test-submodules fastrelease-plan fastrelease-status
export FASTRELEASE_EVIDENCE="$(mktemp -d)/bbolt.json"
make fastrelease-prefetch
# 从可信预取报告导出 FASTRELEASE_EVIDENCE_SHA256
: "${FASTRELEASE_EVIDENCE_SHA256:?trusted digest required}"
GOPROXY=off make release-check RELEASE_CHECK=1
# 仅在获授权的驱动标签发布后执行
make fastrelease-verify FASTRELEASE_TAG=objstore/bbolt/v0.3.6
```

逐模块保存预取摘要、标签、实际提交、CI 和独立消费结果。归档校验和不符时停止发布。可选模块默认只打对应目录标签，下游升级另行实施。
