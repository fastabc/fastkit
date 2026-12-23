// Package automem provides zero-dependency container- and host-aware Go memory
// governance: Linux cgroup v1/v2 and /proc quota detection, GOMEMLIMIT/GOGC
// auto-tuning, ByteBudget, pressure admission gates, and watermark monitoring.
//
// Non-Linux OS probes (darwin/ios/bsd/windows) and Linux sysinfo/statfs
// fallbacks live in the optional github.com/fastabc/fastkit/automem/sysprobe
// submodule so the root fastkit module stays strictly stdlib-only.
package automem
