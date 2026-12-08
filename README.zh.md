# FastKit

`fast*` 生态（`FastMesh`、`FastWAN`、`FastConf`、`FastGate`）共享的 Go 基础设施工具集。

- **零第三方依赖主模块**：仅使用 Go 标准库（系统调用场景除外）。
- **重依赖独立子模块**：需要第三方依赖的能力放入独立 Go 子模块（如 `ruleset`），避免污染上游依赖树。

## 包一览

### 主模块

- `domainmatch`：无指针（GC `noscan`）域名后缀索引与紧凑 ASCII Aho-Corasick 关键词匹配器。
- `fsx`：原子写文件、跨平台文件锁与路径穿越防护。
- `netx`：IP/CIDR 工具、地址绑定、socket 调优与 HTTP JSON 辅助。
- `syncx`：带抖动指数退避与事件防抖合并（coalesce）。
- `lifecycle`：组件启停与优雅退出编排。
- `automem`：跨平台内存配额探测、`ByteBudget` 限额与内存水位监控。

### 独立子模块

- `ruleset`：统一的 `HostSet` / `IPSet` / `RuleSet` 匹配引擎，支持 Clash（`yaml`/`.list`/`.mrs`）与 sing-box（`json`/`.srs`）规则集导入。

## 许可证

[MIT](LICENSE)
