# FastKit

Shared Go infrastructure primitives for the `fast*` ecosystem (`FastMesh`, `FastWAN`, `FastConf`, `FastGate`).

- **Zero-dependency core module**: Go standard library only (plus `golang.org/x/sys` where OS syscalls are required).
- **Isolated optional submodules**: heavy third-party dependencies live in dedicated Go submodules (such as `ruleset`).

## Packages

### Core Module

- `domainmatch`: pointer-free (`noscan`) domain suffix index and compact ASCII Aho-Corasick matcher.
- `fsx`: atomic file writes, cross-platform file locking, and path traversal guards.
- `netx`: IP/CIDR utilities, address binding helpers, socket tuning, and HTTP JSON helpers.
- `syncx`: jittered exponential backoff and event coalescing.
- `lifecycle`: graceful component startup and shutdown orchestration.
- `automem`: cross-platform memory quota detection, `ByteBudget`, and pressure monitoring.

### Submodules

- `ruleset`: unified `HostSet` / `IPSet` / `RuleSet` matching with Clash (`yaml`/`.list`/`.mrs`) and sing-box (`json`/`.srs`) rule-set importers.

## License

[MIT](LICENSE)
