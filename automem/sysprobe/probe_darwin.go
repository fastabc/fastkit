//go:build darwin

package sysprobe

import (
	"github.com/fastabc/fastkit/automem"
	"golang.org/x/sys/unix"
)

// Both macOS and iOS report system memory. Extension budgets belong to
// the host and can be supplied explicitly with automem.WithProvider.
func detectPlatformQuota() automem.Quota {
	totalU, err := unix.SysctlUint64("hw.memsize")
	if err != nil || totalU == 0 || totalU >= uint64(automem.UnlimitedThreshold) {
		return automem.Quota{Source: automem.SourceNone}
	}
	total := int64(totalU)
	var avail int64
	if level, err := unix.SysctlUint32("kern.memorystatus_level"); err == nil && level <= 100 {
		avail = total * int64(level) / 100
	}
	return automem.Quota{
		AvailBytes:       avail,
		LimitBytes:       total,
		Source:           automem.SourceSystem,
		SystemTotalBytes: total,
	}
}

func isRAMBackedDir(string) bool                                       { return false }
func newPlatformHostAvailReader(automem.Quota) func() (uint64, bool)   { return nil }
func newPlatformOSUsageReader(automem.Quota) func() (uint64, uint64)   { return nil }
