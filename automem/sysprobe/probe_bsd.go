//go:build freebsd || openbsd || netbsd || dragonfly

package sysprobe

import (
	"os"
	"runtime"

	"github.com/fastabc/fastkit/automem"
	"golang.org/x/sys/unix"
)

func detectPlatformQuota() automem.Quota {
	total := readBSDPhysMem()
	if total <= 0 {
		return automem.Quota{Source: automem.SourceNone}
	}
	return automem.Quota{
		AvailBytes:       readBSDAvailMem(),
		LimitBytes:       total,
		Source:           automem.SourceSystem,
		SystemTotalBytes: total,
	}
}

func isRAMBackedDir(string) bool                                       { return false }
func newPlatformHostAvailReader(automem.Quota) func() (uint64, bool)   { return nil }
func newPlatformOSUsageReader(automem.Quota) func() (uint64, uint64)   { return nil }

func readBSDAvailMem() int64 {
	if runtime.GOOS != "freebsd" && runtime.GOOS != "dragonfly" {
		return 0
	}
	freePages, err1 := unix.SysctlUint32("vm.stats.vm.v_free_count")
	inactivePages, err2 := unix.SysctlUint32("vm.stats.vm.v_inactive_count")
	if err1 != nil && err2 != nil {
		return 0
	}
	pageSize := int64(os.Getpagesize())
	if pageSize <= 0 {
		pageSize = 4096
	}
	return int64(uint64(freePages)+uint64(inactivePages)) * pageSize
}

func readBSDPhysMem() int64 {
	if v, err := unix.SysctlUint64("hw.physmem64"); err == nil && v > 0 && v < uint64(automem.UnlimitedThreshold) {
		return int64(v)
	}
	if v, err := unix.SysctlUint64("hw.physmem"); err == nil && v > 0 && v < uint64(automem.UnlimitedThreshold) {
		return int64(v)
	}
	if v, err := unix.SysctlUint32("hw.physmem"); err == nil && v > 0 {
		return int64(v)
	}
	return 0
}
