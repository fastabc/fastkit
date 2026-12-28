# FastKit 发版验收

[English](releasing.md) · [工具说明](../tools/README.md) · [模块清单与消费者夹具](../tools/release-policy.json)

FastKit 发布 Go SDK 源码模块，没有 CLI、容器或二进制归档。本次**分两阶段发布**，根 SDK 和三个可选模块统一计划为 v0.3.5，根基线为已发布的 v0.3.3。版本号一致不代表四个标签必须指向同一提交。源码测试、离线候选通过均不等于版本已发布；版本以不可变 Git 标签为准。

## 候选变更与升级顺序

| 顺序 | 拟用标签 | 最低 Go | 对使用方的影响 |
| --- | --- | --- | --- |
| 1 | `v0.3.5` | 1.25.0 | 根模块依旧零外部依赖。`objstore.ErrNotFenced`、`IsNotFenced` 分别更名为 `ErrFenceRejected`、`IsFenceRejected`，**不保留别名**。围栏拒绝仍匹配 `ErrConflict`，不能当作普通的 revision 冲突重试。 |
| 2 | `automem/sysprobe/v0.3.5` | 1.26.0 | `golang.org/x/sys` 从 v0.45.0 升至 v0.51.0，仅此可选探针的最低 Go 从 1.25.0 升至 1.26.0；单独使用根模块不受影响。 |
| 2 | `objstore/bbolt/v0.3.5` | 1.26.0 | 独立嵌入式 B+Tree 存储驱动的首个拟发布标签。使用 bbolt v1.5.1，间接依赖 x/sys v0.51.0；根模块和 etcd 模块均不引入 bbolt。 |
| 2 | `objstore/etcd/v0.3.5` | 1.26.0 | etcd API、client 与 client/pkg 由 v3.7.4 升至 v3.7.5。**不能复用** `objstore/etcd/v0.3.4`，该标签已指向修复租约续约的 `79cd3c9`。 |

已发布的 etcd 适配器 v0.3.4 调用旧名 `objstore.IsNotFenced`，与**根模块** v0.3.5 混用会编译失败。使用 etcd 的宿主请先保留旧版组合，等新适配器验收后再同时升级两者；直接调用上述 API 的代码请同步更名。

重点检查 FastMesh 的 management 集成测试模块和 FastGate 的 CLI 模块：两者目前都固定了旧 etcd 适配器。FastGate 另外固定了 bbolt 的预发布伪版本，待首个 bbolt 标签验收后，在同一次下游变更中改用该标签。准备 FastKit 不会改动这两个仓库。

## 根标签发布前

1. 冻结候选前复核中英文 README、发版说明、模块清单及校验和。可选模块暂时保留**已经发布的根 v0.3.3**；不在 Git 中写入候选根的临时校验和、本地 `replace` 或手工拼出的哈希。
2. 根使用 **Go 1.25.0**、三个可选模块使用 **Go 1.26.0** 执行原生 vet 与 race 测试，另用仓库指定工具链跑全量。将用于隔离集成测试的 `etcd` 可执行文件放进 PATH；因缺少前置条件跳过的测试不能记为通过。涉及的 FastIAM/FastCert 消费路径应另用源码候选联验。
3. 在实际签名候选提交上验收独立根消费者。FastRelease 读取**已提交源码**，不会自动覆盖工作区里的新改动。以下命令从仓库根执行，Go 路径替换为对应版本：

```sh
make GO=/path/to/go1.25.0 GOPROXY=off test-root check-platforms
make GO=/path/to/go1.26.0 GOPROXY=off test-submodules
make GO=/path/to/go1.25.0 GOPROXY=off release-check FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.5 RELEASE_CHECK=1
make fastrelease-plan FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.3.5

# 使用仓库指定的 Go 工具链，并提前预热外部依赖缓存：
make GOPROXY=off test-all check-platforms
make check lint tools-check bench-guard vulnerabilities
```

[CI 工作流](../.github/workflows/ci.yml)只做验收，不自动发布。Linux/macOS/Windows 原生测试与五目标交叉编译分开记录，后者不是跨平台运行时测试。`BASE=none` 表示未做历史 API 比较，不代表兼容性通过。可选模块的 vet/test/lint 默认对接当前根源码，不改受控 pin。本批次 tidy 检查真实的已发布 pin。尚未发布且缺少校验和的 pin 可能回退到本地源码；该结果不能作为发版依据。

## 仅在授权后发布

1. 查远端标签是否占用，推送签名候选，并等待该 SHA 的必需 CI 通过。第一阶段只发布签名根标签。以 `make fastrelease-verify GO=/path/to/go1.25.0 FASTRELEASE_TARGET=. VERSION=v0.3.5` 核验真实消费后，再创建标题为 **v0.3.5 (SDK)** 的根 GitHub Release。
2. 对获授权的可选模块，将根 pin 改为已验证可达的 v0.3.5，以实际发布的校验和执行 tidy；这一轮只修改子模块，不为子模块打标而修改冻结后的根文档。例如 etcd 模块改绑根版本后，执行 `FASTKIT_ROOT_MODE=pinned GO=/path/to/go1.26.0 python3 -B tools/fk.py modules test objstore/etcd`，在无本地替换的情况下验证真实 pin。在 Go 1.26.0 下按表中行分别指定 `FASTRELEASE_TARGET`、`FASTRELEASE_VERSION`，执行严格检查、plan、外部依赖预取，再用同次证据的 SHA-256 做离线 candidate；重跑对应签名提交的 CI。
3. 推送该模块带目录前缀的签名标签，并经网络核验真实标签，例如 `make fastrelease-verify GO=/path/to/go1.26.0 FASTRELEASE_TAG=objstore/etcd/v0.3.5`。不移动旧标签、不关闭校验。未经另行要求，可选模块不单建 GitHub Release。逐模块记录标签、实际提交、CI 和消费验证结果，不能将根模块发布成功记为整批发布完成。
