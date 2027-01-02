# FastKit 发版验收

[English](releasing.md) · [工具说明](../tools/README.md) · [模块策略](../tools/release-policy.json) · [变更记录](../CHANGELOG.md)

FastKit 只发 Go SDK，CI 不发布。使用正式 FastRelease **v0.2.1**；CI 固定 Action 完整提交和 Linux 归档 SHA-256。v0.5.0 有两层依赖、三批发布：① 根；② `automem/sysprobe`、`geo`、`objstore/bbolt`；③ `objstore/etcd`、`observe/otel`。后两批是五个平级 SDK 按批量上限拆分，第三批不依赖第二批。六个 SDK 各自的已发布 API 基线均为 v0.4.0。根的真实 v0.5.0 未发布并验证前，不更新子模块根 pin 或校验和。根为零外部依赖的 Go 1.25.0；五个可选 SDK 均为 Go 1.26.0。

## 日常 CI：源码与已固定依赖分开

`make module-matrix` 从一个 Git 提交读取模块和最低 Go 版本。每个模块用 `fastrelease-source` 演练外部消费者，合成版本不代表正式候选；另外以已发布根 pin 对可选模块运行原生测试。开发时临时绑定根源码的用例也保留。跨平台编译不能替代原生 vet/race、依赖隔离和 API 基线验收。

## 候选：根先发，有变更的子模块在后

获取官方全部真实标签，核对目标标签未占用、基线来自对应模块；正式门禁会拒绝未签名或不受信任的提交；独立于候选配置受信任的 SSH 签名人并执行 `git verify-commit "$RELEASE_SHA"`。冻结前同步 README 中英文、CHANGELOG、安装示例、六模块发版计划及 `FASTRELEASE_DOCS_VERSION`。选用新授权版本，不得复用 v0.4.0；当前六个模块的上一稳定基线均为 v0.4.0。新增 SDK 需专门审核，现有适配器不能冒充首发而跳过 API 比较。

```sh
export GOWORK=off GOTOOLCHAIN=local
export FASTRELEASE_VERSION=v0.5.0
export RELEASE_SHA="$(git rev-parse HEAD)" FASTRELEASE_TARGET=.
make test-root GO="$GO125"
make test-submodules GO="$GO126"   # 临时绑定根源码
make check tools-check check-platforms lint bench-guard vulnerabilities GO="$PROJECT_GO"
make release-check BASE=v0.4.0 GO="$GO125" API_GO="$PROJECT_GO" API_PREFETCH=1
```

同一精确提交通过 CI 后，按授权打根签名标签并验证真实发布渠道。再给目标子模块固定已发布根及两条真实校验和，冻结新的干净签名提交。以 Geo 为例：

```sh
export FASTKIT_ROOT_MODE=pinned FASTRELEASE_TARGET=geo
export RELEASE_SHA="$(git rev-parse HEAD)"
make release-check BASE=v0.4.0 GO="$GO126" API_GO="$PROJECT_GO" API_PREFETCH=1
```

`release-check` 依次核验提交身份、API、最低 Go、真实 pin 原生测试、冻结文档/导入边界、staged tidy 及独立消费者。`qualify --staged` 自动预取、认证和消费同一份临时证据；前置依赖来自真实标签，不能从子模块 HEAD 重建同版本根归档。不启用 `same_commit`，不写回或伪造校验和。

## 发布后

取得真实模块标签之后再运行：

```sh
make fastrelease-verify FASTRELEASE_TARGET=geo VERSION="$FASTRELEASE_VERSION" GO="$GO126"
make release-notes RELEASE_SHA="$RELEASE_SHA" FASTRELEASE_DOCS_VERSION="$FASTRELEASE_VERSION"
```

published 模式按标签取源，不使用 HEAD。逐模块记录 SHA、CI、Go 校验和与消费者证据。获授权后创建根 Release，标题仅版本号，说明只列已验收 SDK。仓内不生成 CLI/二进制制品，也不发布下游。
