//go:build linux

package automem

import "os"

const (
	defaultProcRoot   = "/proc"
	defaultCgroupRoot = "/sys/fs/cgroup"
)

func detectPlatformQuota() Quota {
	q := DetectQuotaFromRoots(defaultProcRoot, defaultCgroupRoot)
	if q.Source != SourceNone {
		return q
	}
	if p := currentProber(); p != nil {
		return p.DetectPlatformQuota()
	}
	return Quota{Source: SourceNone}
}

func isRAMBackedDir(dir string) bool {
	if p := currentProber(); p != nil {
		return p.IsRAMBackedDir(dir)
	}
	return false
}

func newPlatformHostAvailReader(quota Quota) func() (uint64, bool) {
	if quota.IsContainer() {
		return nil
	}
	const meminfoPath = "/proc/meminfo"
	return func() (uint64, bool) {
		return readHostMemAvailableZeroAlloc(meminfoPath)
	}
}

func newPlatformOSUsageReader(Quota) func() (workingSet, totalRSS uint64) {
	pageSize := int64(os.Getpagesize())
	const statmPath = "/proc/self/statm"
	return func() (uint64, uint64) {
		if priv, total, ok := readProcSelfPrivateRSSZeroAlloc(statmPath, pageSize); ok {
			return priv, total
		}
		return 0, 0
	}
}
