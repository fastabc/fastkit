# FastKit v0.2.0 发布验收

[English](releasing.md)

根库、可选平台探针和消费项目拥有独立版本边界。当前根版本为 `v0.2.0`（Git Tag，**没有受控版本常量**）。本地准备和测试通过不代表新版本已经在远端可解析。

| 模块 | 最低 Go | 依赖契约 |
| --- | --- | --- |
| `github.com/fastabc/fastkit` | 1.25.0 | 标准库和自身包，真正零外部依赖 |
| `github.com/fastabc/fastkit/automem/sysprobe` | 1.25.0 | FastKit 根及固定 `golang.org/x/sys`，显式调用 `sysprobe.Enable()` 才启用 |
| `github.com/fastabc/fastkit/objstore/etcd` | 1.26.0 | FastKit 根（`v0.3.0+`）及固定 `go.etcd.io/etcd/client/v3`，可选高可用 etcd 后端（禁用 SQLite/bbolt） |

受控 `automem/sysprobe` manifest 仍固定至当前可达根版本 `v0.2.0`；新增的 `objstore/etcd` 因依赖 `v0.2.0` 之后新增的 `objstore` 与 `cryptox` 密钥环接口，在无 `replace` 前提下固定指向即将发布的根版本 `v0.3.0`（本地与 CI 通过临时 `-modfile` 针对候选根验证）。分阶段发布时必须先发布并验证根版本可解析，再更新各可选子模块的实际依赖校验和并独立打带目录前缀的标签（如 `automem/sysprobe/v0.3.0`、`objstore/etcd/v0.3.0`）。FastKit 采用分阶段发布（未声明 `same_commit`，不套用 `prepare-checksums`），不会自动修改其他项目。

## 本地门禁

分别使用最低版本 Go 1.25.0 与日常工具链（Go 1.27.5）执行 `test-all` 与 `check-platforms`；`release-check` / `fastrelease-candidate` 需使用精确最低版本 Go 1.25.0，`api-check` / `lint` / `vulnerabilities` 使用 Go 1.27.5（完整 Make 目标见 [tools/README.md](../tools/README.md)）：

```sh
# 使用精确最低版本 Go 1.25.0（fastrelease candidate 要求精确最低工具链）：
make GOPROXY=off GO=/path/to/go1.25.0 test-all release-check check-platforms

# 使用项目日常工具链（Go 1.27.5）：
make GOPROXY=off test-all check-platforms
make check lint bench-guard
make api-check API_PREFETCH=1
make vulnerabilities
```

- `test-all`：分别执行根及可选模块的本机 vet/race；通过 `tools/check-deps.sh` 精确检查模块、生产包与测试包导入图，`go list` 失败不会被管道吞掉。
- `check-platforms`：通过 `tools/check-platforms.sh` 在临时目录交叉编译 Linux amd64/arm64、macOS arm64、Windows amd64/arm64 的生产和测试包，可用 `CROSS_TARGETS` 增加目标。可选探针使用临时 alternate modfile 指向当前候选根库交叉编译，不修改受控 pin。非当前平台仅是**编译验证**；ACL、文件锁、非阻塞 I/O、持久化须在各平台原生测试。CI 将 6 单元三平台原生 race 矩阵（Linux/macOS/Windows × Go 1.25.0/1.27.5）与 5 目标 `platforms` 跨平台编译拆分为独立并行作业；正式发版须确认实际候选 commit 的 CI 全绿。
- `check` / `lint` / `tools-check` / `bench-guard` / `vulnerabilities`：覆盖格式检查（`gofmt` + `golangci-lint fmt`）、精确依赖边界、Markdown 本地链接与锚点校验（`tools/doc_links.py`）、只读 `go mod tidy -diff`、工具回归测试（`tools/tests/test_tools.py`）、固定版本 `golangci-lint`（`.golangci.yml`）、`actionlint`、热路径零分配守卫（`domainmatch`、`ruleset`、`netx`）与固定版本 `govulncheck` 漏洞扫描。
- `release-check` / `fastrelease-*`：使用 `fastrelease v0.1.5` 对冻结提交 `HEAD` 执行只读发版门禁，读取 [tools/release-policy.json](../tools/release-policy.json) 与 `tools/testdata/` 下的消费端夹具。`fastrelease check` 检查 Go 基线、预期依赖契约、版本格式及不存在开发替换、占位或测试版本；`fastrelease candidate` 将冻结源码打包为只读本地 File Proxy，在全新 Module Cache 中无 `replace` 执行校验和验证、公开 API 测试与显式探针注册。
- 离线彩排依赖本地缓存的外部模块（`golang.org/x/sys`）；如本地模块缓存为空，可先联网执行一次 `make fastrelease-prefetch`。如需在不改动受控 `go.sum` 的前提下为独立消费者补充可信外部校验和证据，可将私有 `FASTRELEASE_EVIDENCE` 路径传给 `make fastrelease-prefetch`，核验其输出的 `evidence_sha256` 后再传给离线 `make fastrelease-candidate`。候选模拟版本不可能存在于公网 SumDB，`fastrelease` 仅临时隔离候选模块命名空间，绝不修改全局 Go 配置，也不创建真实标签、不上传、不改消费仓。
- `api-check`：委托 `fastrelease api-check`（需 Go 1.26+ 以运行固定版本的 `apidiff`）执行离线同仓依赖解析与并发 API 兼容性检查。当前针对 `BASE=v0.2.0`，通过 [tools/release-policy.v0.2.0.json](../tools/release-policy.v0.2.0.json) 提供当时 `scripts/testdata/` 夹具路径，且 `API_TARGET` 默认 `.`（因 `automem/sysprobe` 尚未打标）；待包含 `tools/testdata/` 的新根标签成为 `BASE` 后自动切换为无历史策略模式。冷缓存可加 `API_PREFETCH=1`，补丁版本检查传 `API_VERSION=next-patch`，本地快速迭代可传 `API_SKIP_PIN_ONLY=1`。
- CI 通过固定完整提交 SHA 的 FastRelease Composite Action 与独立固定的 Linux `amd64` 归档 SHA-256 安装 `fastrelease v0.1.5`，拆分为并行门禁：`modules`（动态发现 SDK Go 基线）、无 Go 工具链的 `release-gates`（`check`、选择/全量 `plan`、`status`）、`native`（6 单元原生 race + `bench-guard`）、`platforms`（5 目标跨平台编译）、`fastrelease`（按各 SDK Go 基线先执行严格无外部证据的离线根模块 `candidate`，再执行带 `evidence_sha256` 校验的离线全量 `candidate`）、`api-check`、`vulnerabilities` 与 `lint`（SHA-256 校验预编译 `golangci-lint`、`check` 及 `actionlint`）。本地快捷入口包括 `make module-matrix`、`make fastrelease-check`、`make fastrelease-plan`、`make fastrelease-status`、`make fastrelease-prefetch`、`make fastrelease-candidate`、`make fastrelease-verify` 与 `make api-check`。实际打标、发布和各系统原生探针测试仍保留在本仓内。

## 获明确授权后的正式版本步骤

1. 核对候选 diff、依赖图、原生测试、跨平台 compile-only、静态/API/漏洞门禁和本地源码彩排。发布 manifest 不允许 replace、exclude、占位或测试版本。演练仅证明本地源码打包、可独立消费，不代表真实远端版本有效。
2. 单独授权后核实根版本尚未使用，推送已签名且获批的提交，确认该精确 commit 的 CI 全绿，再创建并推送不可变签名版本标签。再用正常校验策略，从空缓存以真实根标签运行外部消费者（`make fastrelease-verify VERSION=vX.Y.Z FASTRELEASE_TARGET=.`），禁止本地替换。
3. 如果需要再将独立平台探针固定到已可达的根版本，复验其实际独立源码发布后推送嵌套标签，并通过 `make fastrelease-verify FASTRELEASE_TAG=automem/sysprobe/vX.Y.Z` 复验。之后只有用户明确要求才升级下游。

CI 仅在 main/master 更新及 Pull Request 时验证；没有标签自动发版、写权限或发布步骤。
