//go:build ios

package sysprobe

import (
	"github.com/fastabc/fastkit/automem"
	"golang.org/x/sys/unix"
)

const iosPacketTunnelLimitBytes int64 = 50 << 20

func detectPlatformQuota() automem.Quota {
	sysTotal := iosPacketTunnelLimitBytes
	if totalU, err := unix.SysctlUint64("hw.memsize"); err == nil && totalU > 0 && totalU < uint64(automem.UnlimitedThreshold) {
		sysTotal = int64(totalU)
	}
	avail := iosPacketTunnelLimitBytes
	if level, err := unix.SysctlUint32("kern.memorystatus_level"); err == nil && level <= 100 {
		if est := sysTotal * int64(level) / 100; est > 0 && est < avail {
			avail = est
		}
	}
	return automem.Quota{
		AvailBytes:       avail,
		LimitBytes:       iosPacketTunnelLimitBytes,
		Source:           automem.SourceJetsam,
		SystemTotalBytes: sysTotal,
	}
}

func isRAMBackedDir(string) bool                                       { return false }
func newPlatformHostAvailReader(automem.Quota) func() (uint64, bool)   { return nil }
func newPlatformOSUsageReader(automem.Quota) func() (uint64, uint64)   { return nil }
