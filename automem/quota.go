package automem

import (
	"os"
	"path/filepath"
	"sync/atomic"
)

const (
	// UnlimitedThreshold treats cgroup/OS memory limits at or above 1 EiB as unlimited.
	UnlimitedThreshold int64 = 1 << 60

	// DefaultProcRoot and DefaultCgroupRoot locate standard Linux proc/cgroup mounts.
	DefaultProcRoot   = "/proc"
	DefaultCgroupRoot = "/sys/fs/cgroup"
)

// PlatformProber supplies optional OS syscall-backed memory probes registered
// by github.com/fastabc/fastkit/automem/sysprobe via RegisterPlatformProber.
type PlatformProber interface {
	DetectPlatformQuota() Quota
	IsRAMBackedDir(dir string) bool
	NewHostAvailReader(quota Quota) func() (uint64, bool)
	NewOSUsageReader(quota Quota) func() (workingSet, totalRSS uint64)
}

var registeredProber atomic.Pointer[PlatformProber]

// RegisterPlatformProber installs or clears the optional PlatformProber.
func RegisterPlatformProber(p PlatformProber) {
	if p == nil {
		registeredProber.Store(nil)
		return
	}
	registeredProber.Store(&p)
}

func currentProber() PlatformProber {
	if pp := registeredProber.Load(); pp != nil {
		return *pp
	}
	return nil
}

// ReadHostMemAvailableZeroAlloc parses /proc/meminfo in a fixed buffer.
// Opening the file may allocate.
func ReadHostMemAvailableZeroAlloc(meminfoPath string) (uint64, bool) {
	return readHostMemAvailableZeroAlloc(meminfoPath)
}

// ReadCgroupWorkingSetZeroAlloc parses cgroup counters in fixed buffers.
// Opening the files may allocate.
func ReadCgroupWorkingSetZeroAlloc(usageFile, statFile, inactiveKey string) (workingSet, totalUsage uint64, ok bool) {
	return readCgroupWorkingSetZeroAlloc(usageFile, statFile, inactiveKey)
}

// ReadProcSelfPrivateRSSZeroAlloc parses /proc/self/statm in a fixed buffer.
// Opening the file may allocate.
func ReadProcSelfPrivateRSSZeroAlloc(statmPath string, pageSize int64) (privateBytes, totalRSS uint64, ok bool) {
	return readProcSelfPrivateRSSZeroAlloc(statmPath, pageSize)
}

// QuotaSource identifies where the effective memory limit was discovered.
type QuotaSource string

const (
	SourceCgroupV1  QuotaSource = "cgroupv1"
	SourceCgroupV2  QuotaSource = "cgroupv2"
	SourceEnv       QuotaSource = "env"
	SourceJetsam    QuotaSource = "jetsam"
	SourceJobObject QuotaSource = "jobobject"
	SourceNone      QuotaSource = "none"
	SourceSystem    QuotaSource = "system"
)

// Quota describes the memory limit and current usage detected for the process.
type Quota struct {
	AvailBytes       int64  // smallest available headroom across known cgroup limits
	CgroupPath       string // leaf containing the process
	CgroupRoot       string // mount root bounding ancestor pressure checks
	LimitBytes       int64
	Source           QuotaSource
	StatFile         string
	SystemTotalBytes int64
	UsageBytes       int64
	UsageFile        string
}

// IsCgroup reports whether the quota originates from Linux cgroups v1 or v2.
func (q Quota) IsCgroup() bool {
	return q.Source == SourceCgroupV1 || q.Source == SourceCgroupV2
}

// IsContainer reports whether the quota originates from a container, OS job
// sandbox, or mobile extension memory ceiling (Linux cgroups v1/v2, Windows
// Job Object, or Apple iOS/iPadOS Jetsam).
func (q Quota) IsContainer() bool {
	return q.IsCgroup() || q.Source == SourceJobObject || q.Source == SourceJetsam
}

// DetectQuota queries container/job limits first and falls back to host physical
// memory (matching automemlimit's ApplyFallback(FromCgroup, FromSystem) model).
func DetectQuota() Quota {
	return detectPlatformQuota()
}

// DetectQuotaFromRoots inspects procRoot (e.g. "/proc") and cgroupRoot
// (e.g. "/sys/fs/cgroup") to resolve Linux container or host memory quotas.
func DetectQuotaFromRoots(procRoot, cgroupRoot string) Quota {
	sysTotal, sysAvail, sysOK := readProcMemInfo(filepath.Join(procRoot, "meminfo"))

	selfCgroupData, err := os.ReadFile(filepath.Join(procRoot, "self", "cgroup"))
	if err == nil {
		v2Rel, v1MemRel, hasV2, hasV1 := ParseProcSelfCgroup(string(selfCgroupData))
		if hasV2 {
			if q, ok := readCgroupV2Quota(cgroupRoot, v2Rel, sysTotal); ok {
				q.SystemTotalBytes = sysTotal
				return q
			}
		}
		if hasV1 {
			if q, ok := readCgroupV1Quota(cgroupRoot, v1MemRel, sysTotal); ok {
				q.SystemTotalBytes = sysTotal
				return q
			}
		}
	}

	// Fallback probe for container environments where /proc/self/cgroup is
	// masked or absent while /sys/fs/cgroup directly exposes limits.
	if q, ok := readCgroupV2Quota(cgroupRoot, "/", sysTotal); ok {
		q.SystemTotalBytes = sysTotal
		return q
	}
	if q, ok := readCgroupV1Quota(cgroupRoot, "/", sysTotal); ok {
		q.SystemTotalBytes = sysTotal
		return q
	}

	if sysOK && sysTotal > 0 {
		rss := readProcSelfRSS(procRoot)
		return Quota{
			AvailBytes:       sysAvail,
			LimitBytes:       sysTotal,
			Source:           SourceSystem,
			SystemTotalBytes: sysTotal,
			UsageBytes:       rss,
		}
	}
	return Quota{Source: SourceNone}
}
