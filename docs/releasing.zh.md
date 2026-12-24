# FastKit v0.2.0 发布验收

[English](releasing.md)

根库、可选平台探针和消费项目拥有独立版本边界。当前根版本为 `v0.2.0`（Git Tag，**没有受控版本常量**）。本地准备和测试通过不代表新版本已经在远端可解析。

| 模块 | 最低 Go | 依赖契约 |
| --- | --- | --- |
| `github.com/fastabc/fastkit` | 1.25.0 | 标准库和自身包，真正零外部依赖 |
| `github.com/fastabc/fastkit/automem/sysprobe` | 1.25.0 | FastKit 根及固定 `golang.org/x/sys`，显式调用 `sysprobe.Enable()` 才启用 |

当前受控 sysprobe manifest 已固定至可达根版本 `v0.2.0`。后续发版时不要仅为准备根发版就改成尚不可解析的版本；如需发布配套 sysprobe，先确保新根版本可解析，再更新并校验可选模块的实际依赖，然后独立打带目录前缀的标签（如 `automem/sysprobe/v0.2.0`）。不会自动修改其他项目。

## 本地门禁

使用已安装的最低 Go 1.25.0 执行一次，再用日常工具链复验：

```sh
# 可通过 GO=/absolute/path/to/go 指定实际工具链，门禁禁用 GOWORK。
make GOPROXY=off test-all release-check
make GOPROXY=off check-platforms
```

- `test-all`：分别执行根及可选模块的本机 vet/race；精确检查模块、生产包与测试包导入图，`go list` 失败不会被管道吞掉。`check-release-manifests` 检查 Go 基线、预期依赖、版本格式及不存在开发替换、占位和测试版本。
- `check-platforms`：在临时目录交叉编译 Linux amd64/arm64、macOS arm64、Windows amd64/arm64 的生产和测试包，可用 `CROSS_TARGETS` 增加目标。可选探针使用临时 alternate modfile 指向当前候选根库交叉编译，不修改受控 pin。非当前平台仅是**编译验证**；ACL、文件锁、非阻塞 I/O、持久化须在各平台原生测试。CI 配置 Linux/macOS/Windows 原生 race 测试矩阵；正式发版须确认实际候选 commit 的 CI 全绿。
- `release-check` / `test-release-dryrun`：按当前候选源码（含工作区受控及非忽略的未跟踪文件，不含被忽略的本地缓存）生成临时 Go Module Archive 和内容决定的测试版本 `v0.2.0-testrelease.g...`。仅临时 sysprobe manifest 指向这个模拟根版本。独立两个 Consumer、新 Module Cache、严格本地 File Proxy、没有 replace，执行 checksum verify、公开 API 测试和显式注册探针。根 Consumer 不得出现外部模块，可选 Consumer 只额外含 sysprobe 与固定的 `x/sys`。Python 3 仅用于临时打包，不是 Go 库依赖。
- 离线彩排依赖已缓存的 `x/sys` ZIP、元信息和受控模块校验和；使用前确保缓存可用。模拟私有版本不可能存在于公网上的 SumDB，仅临时该模块命名空间豁免，绝不改全局校验设置。操作不访问外部代理、不创建真实标签、不上传、不改其他消费仓。

## 获明确授权后的正式版本步骤

1. 核对候选 diff、依赖图、原生测试、跨平台 compile-only 和本地源码彩排。发布 manifest 不允许 replace、exclude、占位或测试版本。演练仅证明本地源码打包、可独立消费，不代表真实远端版本有效。
2. 单独授权后核实根版本尚未使用，推送已签名且获批的提交，确认该精确 commit 的 CI 全绿，再创建并推送不可变签名版本标签。再用正常校验策略，从空缓存以真实根标签运行外部消费者，禁止本地替换。
3. 如果需要再将独立平台探针固定到已可达的根版本，并复验其实际独立源码发布。之后只有用户明确要求才升级下游。

CI 仅在 main/master 更新及 Pull Request 时验证；没有标签自动发版、写权限或发布步骤。
