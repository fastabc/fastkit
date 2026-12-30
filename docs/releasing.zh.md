# FastKit 发版验收

[English](releasing.md) · [工具说明](../tools/README.md) · [模块策略](../tools/release-policy.json) · [变更记录](../CHANGELOG.md)

FastKit 只发布 Go SDK。CI 验收，但不发布、部署或构建 CLI。使用完整 Git 历史与最新标签，核对本地标签与远端对象、候选提交签名及精确 SHA。以下 `GO125`、`GO126` 与 `PROJECT_GO` 是最低版本与项目工具链的可执行文件绝对路径，FastRelease 固定 v0.1.5。

离线门禁不证明远端标签齐全，也不替你信任签名公钥。先从已确认的官方 origin 获取全部标签，核对远端标签对象与待发标签不存在，并用受信 SSH 签名名单执行 `git verify-commit "$RELEASE_SHA"`。在独立干净检出中验收；所有 FastRelease 归档检查固定 SHA，源测试和消费者验证结束后再次确认 HEAD 和工作树。推标签前再核对远端是否已存在，禁止强推覆盖。

## A：先发根 SDK

v0.4.0 根仅依赖标准库、Go 1.25.0；五个可选模块仍为 Go 1.26.0。根、Geo、bbolt、etcd 与 sysprobe 的上一稳定版为各自 v0.3.7。新 OTel 模块没有 v0.3.7 基线。冻结前先在隔离的源码绑定环境中验证真实宿主入口与 UI，不以临时替换冒充已发布消费。不要提前制造根模块校验和。

```sh
export GOWORK=off GOTOOLCHAIN=local
unset FASTKIT_ETCD_ENDPOINTS
make test-root GO="$GO125"
make test-submodules GO="$GO126"                 # 含 OTel 源码模式
make check tools-check check-platforms lint bench-guard vulnerabilities GO="$PROJECT_GO"
export RELEASE_SHA="$(git rev-parse HEAD)" FASTRELEASE_TARGET=. FASTRELEASE_VERSION=v0.4.0
make fastrelease-plan fastrelease-status
make release-check BASE=v0.3.7 GO="$GO125" API_GO="$PROJECT_GO" API_PREFETCH=1
```

`release-check` 要求干净、完整的候选提交及明确的目标、版本、真实历史基线，先比 API，再严格校验清单与独立消费者。日常 `make api-check BASE=none` 的跳过结果不能用于发版。预取 API 依赖后可通过已核准的 `FASTRELEASE_APIDIFF` 独立离线运行。等同 SHA 的原生 CI 通过，区分原生测试和跨平台编译，按授权推根签名标签后，再从公共代理、校验库及直连源验证真实消费，并运行 `make fastrelease-verify GO="$GO125" FASTRELEASE_TARGET=. VERSION=v0.4.0`。绝不移动历史标签或绕过校验。

## B：按依赖顺序发有变更的可选模块

根真实可消费后，再在各目标的 go.mod/go.sum 固定实际版本及两条校验和，冻结新的签名提交并重新验收。Geo 等已发模块填写自己的真实基线 `BASE=v0.3.7`；新 OTel 须明确 `BASE=first` 并确认历史无模块标签。首发不等于 API 兼容比较通过。根阶段的 OTel 源码 vet/race 不代替正式候选。v0.4.0 中 bbolt、sysprobe 作为明确授权的最后依赖更新批次，独立验收后发布。

```sh
set -eu
export FASTKIT_ROOT_MODE=pinned FASTRELEASE_VERSION=v0.4.0
export RELEASE_SHA="$(git rev-parse HEAD)"
make test-submodules GO="$GO126"
# 一次只选一个已授权模块，例如 geo、objstore/etcd、observe/otel。
export FASTRELEASE_TARGET=geo BASE=v0.3.7
dir="$(mktemp -d)"
export FASTRELEASE_EVIDENCE="$dir/evidence.json"
make -s fastrelease-prefetch GO="$GO126" > "$dir/receipt.json"
FASTRELEASE_EVIDENCE_SHA256="$(jq -er .evidence_sha256 "$dir/receipt.json")"
export FASTRELEASE_EVIDENCE_SHA256
make release-check GO="$GO126" API_GO="$PROJECT_GO" API_PREFETCH=1
```

严格区分前置联网取证和离线 candidate。各模块标签指向本模块已验收的 SHA。按授权推送后清空候选 evidence 变量，再运行 `make fastrelease-verify GO="$GO126" FASTRELEASE_TAG="$FASTRELEASE_TARGET/v0.4.0"`。逐模块记录 SHA、CI、tag、真实校验和与消费结果。仅创建标题 **v0.4.0** 的根 GitHub Release，说明里只列实际验收的模块；不发布下游。v0.3.7 的五个历史标签均保持不变。
