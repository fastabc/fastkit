//go:build linux

package sysprobe

import (
	"os"
	"path/filepath"

	"github.com/fastabc/fastkit/automem"
	"golang.org/x/sys/unix"
)

const (
	linuxRamfsMagic = 0x858458f6
	linuxTmpfsMagic = 0x01021994
)

func detectPlatformQuota() automem.Quota {
	var si unix.Sysinfo_t
	if err := unix.Sysinfo(&si); err == nil {
		unit := uint64(si.Unit)
		if unit == 0 {
			unit = 1
		}
		total := uint64(si.Totalram) * unit
		avail := (uint64(si.Freeram) + uint64(si.Bufferram)) * unit
		if total > 0 && total < uint64(automem.UnlimitedThreshold) {
			return automem.Quota{
				AvailBytes:       int64(avail),
				LimitBytes:       int64(total),
				Source:           automem.SourceSystem,
				SystemTotalBytes: int64(total),
			}
		}
	}
	return automem.Quota{Source: automem.SourceNone}
}

func isRAMBackedDir(dir string) bool {
	if dir == "" {
		return false
	}
	var st unix.Statfs_t
	for cur := filepath.Clean(dir); ; {
		if err := unix.Statfs(cur, &st); err == nil {
			// Linux filesystem magic numbers are 32-bit, including on systems
			// where statfs.Type sign-extends the high bit (ramfs).
			magic := uint32(st.Type)
			return magic == linuxTmpfsMagic || magic == linuxRamfsMagic
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return false
}

func newPlatformHostAvailReader(quota automem.Quota) func() (uint64, bool) {
	if quota.IsContainer() {
		return nil
	}
	return func() (uint64, bool) {
		return automem.ReadHostMemAvailableZeroAlloc("/proc/meminfo")
	}
}

func newPlatformOSUsageReader(quota automem.Quota) func() (uint64, uint64) {
	if quota.IsCgroup() && quota.UsageFile != "" {
		usageFile := quota.UsageFile
		statFile := quota.StatFile
		inactiveKey := "inactive_file"
		if quota.Source == automem.SourceCgroupV1 {
			inactiveKey = "total_inactive_file"
		}
		return func() (uint64, uint64) {
			if ws, total, ok := automem.ReadCgroupWorkingSetZeroAlloc(usageFile, statFile, inactiveKey); ok {
				return ws, total
			}
			return 0, 0
		}
	}
	pageSize := int64(os.Getpagesize())
	return func() (uint64, uint64) {
		if priv, total, ok := automem.ReadProcSelfPrivateRSSZeroAlloc("/proc/self/statm", pageSize); ok {
			return priv, total
		}
		return 0, 0
	}
}
