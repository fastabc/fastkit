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

- `test-all`：分别执行根及可选模块的本机 vet/race；通过 `tools/check-deps.sh` 精确检查模块、生产包与测试包导入图，`go list` 失败不会被管道吞掉。
- `check-platforms`：通过 `tools/check-platforms.sh` 在临时目录交叉编译 Linux amd64/arm64、macOS arm64、Windows amd64/arm64 的生产和测试包，可用 `CROSS_TARGETS` 增加目标。可选探针使用临时 alternate modfile 指向当前候选根库交叉编译，不修改受控 pin。非当前平台仅是**编译验证**；ACL、文件锁、非阻塞 I/O、持久化须在各平台原生测试。CI 配置 Linux/macOS/Windows 原生 race 测试矩阵；正式发版须确认实际候选 commit 的 CI 全绿。
- `release-check` / `fastrelease-*`：使用 `fastrelease v0.1.3` 对冻结提交 `HEAD` 执行只读发版门禁，读取 [tools/release-policy.json](../tools/release-policy.json) 与 `tools/testdata/` 下的消费端夹具。`fastrelease check` 检查 Go 基线、预期依赖契约、版本格式及不存在开发替换、占位或测试版本；`fastrelease candidate` 将冻结源码打包为只读本地 File Proxy，在全新 Module Cache 中无 `replace` 执行校验和验证、公开 API 测试与显式探针注册（无 Python 依赖）。
- 离线彩排依赖本地缓存的外部模块（`golang.org/x/sys`）；如本地模块缓存为空，可先联网执行一次 `make fastrelease-prefetch`。候选模拟版本不可能存在于公网 SumDB，`fastrelease` 仅临时隔离候选模块命名空间，绝不修改全局 Go 配置，也不创建真实标签、不上传、不改消费仓。
- CI 通过固定完整提交 SHA 的 FastRelease Composite Action 安装 `fastrelease v0.1.3`，使用独立固定的归档 SHA-256 对照 `SHA256SUMS` 及下载的归档进行校验，再执行 `check`、仅选根模块（`--target .`）与全量 `plan`、`prefetch` 及选择/全量 `candidate`，与三平台原生测试矩阵并行。本地快捷入口为 `make fastrelease-check`、`make fastrelease-plan`、`make fastrelease-prefetch`、`make fastrelease-candidate`（需 Go 1.25.0）。实际打标、发布和各系统原生探针测试仍保留在本仓内。

## 获明确授权后的正式版本步骤

1. 核对候选 diff、依赖图、原生测试、跨平台 compile-only 和本地源码彩排。发布 manifest 不允许 replace、exclude、占位或测试版本。演练仅证明本地源码打包、可独立消费，不代表真实远端版本有效。
2. 单独授权后核实根版本尚未使用，推送已签名且获批的提交，确认该精确 commit 的 CI 全绿，再创建并推送不可变签名版本标签。再用正常校验策略，从空缓存以真实根标签运行外部消费者，禁止本地替换。
3. 如果需要再将独立平台探针固定到已可达的根版本，并复验其实际独立源码发布。之后只有用户明确要求才升级下游。

CI 仅在 main/master 更新及 Pull Request 时验证；没有标签自动发版、写权限或发布步骤。
