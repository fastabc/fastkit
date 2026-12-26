# FastKit 发版验收

[English](releasing.md)

FastKit 发布的是 Go SDK 源码模块，不发布二进制或容器。本次拟以已发布的 `v0.3.1` 为基线，验收根模块候选 `v0.3.2`。候选版本号、本地测试通过、归档彩排成功，都不表示版本已发布；版本依据是不可变 Git 标签，而不是源码常量。

| 源码模块 | 最低 Go | 依赖及发布边界 |
| --- | --- | --- |
| `github.com/fastabc/fastkit` | 1.25.0 | 仅依赖标准库和自身包。含 `tlsstore`；导入它不需要签发服务、DNS 驱动或 etcd 客户端。 |
| `…/automem/sysprobe` | 1.25.0 | 固定根库 `v0.3.1` 和 `golang.org/x/sys`；显式调用 `sysprobe.Enable()` 才启用。 |
| `…/objstore/etcd` | 1.26.0 | 固定根库 `v0.3.1` 和 etcd v3 客户端；只有选用此后端的消费方需要 etcd。 |

## 候选版本变更

- **TLS 托管：** `tlsstore` 从内存提供外部签发的 PEM 证书并热载有效的新证书。候选异常时不替换已验证的证书，旧证书过期后不再提供。签发和续签仍由签发方负责。
- **文件读取与恢复：** `fsx.Roots.ReadFile` 在固定根目录内有界读取。文件存储在发布检查点前校验快照大小；超限时保留旧快照和 WAL。严格只读检查 WAL 时，不再将末尾残缺的帧视为正常结束；读取活跃日志尾部时仍可显式开启容错。

- **存储包装链：** 能力探测保留整条包装链的只读语义，并安全处理不可比较的 Go 值。
- **可选 etcd（后续独立发布）：** 同一持续运行的集群内，同名租约的 token 单调递增，续期保持 token。更新已有网络间接依赖，不影响根库依赖边界。不得跨版本、恢复的快照或重建的集群比较 token。

## 验收源码

在复审过的提交上执行下列命令。FastRelease 读取已提交的源码，因此旧提交的输出不能证明工作区的新修复通过。工具要求见 [tools/README.md](../tools/README.md)，模块清单与消费端夹具配置见 [tools/release-policy.json](../tools/release-policy.json)。

```sh
# 使用根模块的精确最低工具链；单独验收根模块，不把可选模块算进来。
make GO=/path/to/go1.25.0 GOPROXY=off test-all check-platforms
make GO=/path/to/go1.25.0 GOPROXY=off release-check FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.2 RELEASE_CHECK=1

# 使用日常工具链（Go 1.27.5）。
make GOPROXY=off test-all check-platforms
make check lint tools-check bench-guard vulnerabilities
```

- **开发阶段 API 策略：** FastKit v0.3.2 不要求兼容历史版本。本仓选择 `BASE=none`，旧版 API 比较应记为**不适用**，不能记为通过。当前公开接口仍须由独立源码消费端验证能编译且行为正确。该决定不修改 FastRelease 工具。
- **平台证据：** 本机 vet/race 仅覆盖所选 Go 版本能够支持的模块；Go 1.25 不验证 etcd 模块。单独验证 etcd 运行时集成需将 `etcd` 可执行文件放入 PATH。CI 有 6 个原生组合（Linux/macOS/Windows × Go 1.25.0/1.27.5）；`check-platforms` 的 5 个 Linux/macOS/Windows 目标只证明可编译，不代表已在对应平台运行。可选包通过临时 modfile 对接当前根库，不修改受控依赖版本。
- **打包证据：** `fastrelease check`、`plan`、`status` 用于核对版本和发布拓扑；`candidate` 使用独立模块缓存和本地代理验证消费端，不改下游、不打标签。按目标模块的精确最低 Go 验收。外部依赖若需预取，离线验收必须使用同一候选、模块和工具链的补充证据及其 SHA-256。彩排不等于真实标签可用。
- **CI：** [工作流](../.github/workflows/ci.yml) 将 FastRelease 固定到提交并校验归档摘要。正式发布前必须确认精确候选提交的原生测试、当前消费端契约、打包、依赖、lint 和漏洞门禁；该工作流只验收，不代为发布。

## 仅在获得授权后发布

1. 确认根版本未被占用，冻结已签名的源码提交，完成上述门禁。推送该提交，待精确提交的 CI 通过，再创建并推送签名根标签。
2. 用真实发布标签、空消费端缓存与正常校验和策略验证，不使用本地替换：`make fastrelease-verify VERSION=vX.Y.Z FASTRELEASE_TARGET=.`。
3. 两个可选模块**后发且需分别授权**。固定已经可达的根版本，记录真实校验和（无 `replace`），使用该模块的精确最低 Go 验收，发布并验证带目录前缀的标签，例如 `make fastrelease-verify FASTRELEASE_TAG=objstore/etcd/vX.Y.Z`；探针对应 `automem/sysprobe/vX.Y.Z`。准备根版本不改两个子模块的 manifest，也不升级下游。该分阶段策略不要求所有标签指向同一提交。
