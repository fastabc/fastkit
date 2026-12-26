# FastKit 发版验收

[English](releasing.md)

FastKit 发布的是 Go SDK 源码模块，不发布二进制或容器。本次拟以已发布的 `v0.3.2` 为基线，验收根模块候选 `v0.3.3`。候选版本号、本地测试通过、归档彩排成功，都不表示版本已发布；版本依据是不可变 Git 标签，而不是源码常量。

| 源码模块 | 最低 Go | 依赖及发布边界 |
| --- | --- | --- |
| `github.com/fastabc/fastkit` | 1.25.0 | 仅依赖标准库和自身包。含 `tlsstore`；导入它不需要签发服务、DNS 驱动或 etcd 客户端。 |
| `…/automem/sysprobe` | 1.25.0 | 固定已发布根库（本批次 `v0.3.3`）和 `golang.org/x/sys`；显式调用 `sysprobe.Enable()` 才启用。 |
| `…/objstore/etcd` | 1.26.0 | 固定已发布根库（本批次 `v0.3.3`）和 etcd v3 客户端；只有选用此后端的消费方需要 etcd。 |

## 候选版本变更

- **固定根目录原子写：** `fsx.WriteFileAtomicAt` 使用已打开的可信根目录，区分重命名可见和文件/目录持久化；覆盖目录变化和 sync 失败场景。
- **对象存储查询：** `Range.Limit` 有序限额，`KeysOnly` 仅键及 revision（不含 Lease），在文件、内存、加密与 etcd 后端一致；Watch 拒绝截断投影，完整元数据使用普通 `ListMeta`。
- **带对象租约的原子变更：** 同一次 `Apply` 可包含 CheckOnly 和带 Lease 创建/更新；拒绝过期 Lease 或围栏检查时不部分写入。旧单租约 WAL 与新多租约记录均覆盖崩溃恢复。
- **续约：** file 的有效对象租约续活不再等待无关磁盘刷写；etcd 的 metadata 未变化的命名租约续约不推进 MVCC revision。原生 TTL 存在秒级精度，无法确认状态时保持 fail-closed。
- **消费者联验：** 发版前以 FastIAM 与 FastCert 真实代码测试候选，发布后再次验证实际公共模块消费者。

## 验收源码

在复审过的提交上执行下列命令。FastRelease 读取已提交的源码，因此旧提交的输出不能证明工作区的新修复通过。工具要求见 [tools/README.md](../tools/README.md)，模块清单与消费端夹具配置见 [tools/release-policy.json](../tools/release-policy.json)。

```sh
# 使用根模块的精确最低工具链；单独验收根模块，不把可选模块算进来。
make GO=/path/to/go1.25.0 GOPROXY=off test-all check-platforms
make GO=/path/to/go1.25.0 GOPROXY=off release-check FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.3 RELEASE_CHECK=1

# 使用日常工具链（Go 1.27.5）。
make GOPROXY=off test-all check-platforms
make check lint tools-check bench-guard vulnerabilities
```

- **开发阶段 API 策略：** FastKit v0.3.3 不要求兼容历史版本。本仓选择 `BASE=none`，旧版 API 比较应记为**不适用**，不能记为通过。当前公开接口仍须由独立源码消费端验证能编译且行为正确。该决定不修改 FastRelease 工具。
- **平台证据：** 本机 vet/race 仅覆盖所选 Go 版本能够支持的模块；Go 1.25 不验证 etcd 模块。单独验证 etcd 运行时集成需将 `etcd` 可执行文件放入 PATH。CI 有 6 个原生组合（Linux/macOS/Windows × Go 1.25.0/1.27.5）；`check-platforms` 的 5 个 Linux/macOS/Windows 目标只证明可编译，不代表已在对应平台运行。可选包通过临时 modfile 对接当前根库，不修改受控依赖版本。
- **打包证据：** `fastrelease check`、`plan`、`status` 用于核对版本和发布拓扑；`candidate` 使用独立模块缓存和本地代理验证消费端，不改下游、不打标签。按目标模块的精确最低 Go 验收。外部依赖若需预取，离线验收必须使用同一候选、模块和工具链的补充证据及其 SHA-256。彩排不等于真实标签可用。
- **CI：** [工作流](../.github/workflows/ci.yml) 将 FastRelease 固定到提交并校验归档摘要。正式发布前必须确认精确候选提交的原生测试、当前消费端契约、打包、依赖、lint 和漏洞门禁；该工作流只验收，不代为发布。

## 仅在获得授权后发布

1. 确认根版本未被占用，冻结已签名的源码提交，完成上述门禁。推送该提交，待精确提交的 CI 通过，再创建并推送签名根标签。
2. 用真实发布标签、空消费端缓存与正常校验和策略验证，不使用本地替换：`make fastrelease-verify VERSION=vX.Y.Z FASTRELEASE_TARGET=.`。
3. 两个可选模块**后发且需分别授权**。固定已经可达的根版本，记录真实校验和（无 `replace`），使用该模块的精确最低 Go 验收，发布并验证带目录前缀的标签，例如 `make fastrelease-verify FASTRELEASE_TAG=objstore/etcd/vX.Y.Z`；探针对应 `automem/sysprobe/vX.Y.Z`。准备根版本不改两个子模块的 manifest，也不升级下游。该分阶段策略不要求所有标签指向同一提交。
