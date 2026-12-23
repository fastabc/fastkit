// Package sysprobe registers OS syscall-backed memory probes for
// github.com/fastabc/fastkit/automem (darwin/ios/bsd/windows and Linux
// sysinfo/statfs fallbacks). Call Enable() explicitly during process startup.
package sysprobe

import "github.com/fastabc/fastkit/automem"

type osProber struct{}

func (osProber) DetectPlatformQuota() automem.Quota { return detectPlatformQuota() }
func (osProber) IsRAMBackedDir(dir string) bool     { return isRAMBackedDir(dir) }
func (osProber) NewHostAvailReader(q automem.Quota) func() (uint64, bool) {
	return newPlatformHostAvailReader(q)
}
func (osProber) NewOSUsageReader(q automem.Quota) func() (uint64, uint64) {
	return newPlatformOSUsageReader(q)
}

// Enable registers osProber with automem explicitly (no init() side effects).
func Enable() {
	automem.RegisterPlatformProber(osProber{})
}
