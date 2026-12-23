//go:build windows

package sysprobe

import (
	"unsafe"

	"github.com/fastabc/fastkit/automem"
	"golang.org/x/sys/windows"
)

const (
	jobObjectExtendedLimitInformation = 9
	jobObjectLimitJobMemory           = 0x00000200
	jobObjectLimitProcessMemory       = 0x00000100
)

var (
	modKernel32              = windows.NewLazySystemDLL("kernel32.dll")
	procGlobalMemoryStatusEx = modKernel32.NewProc("GlobalMemoryStatusEx")
	procGetProcessMemoryInfo = modKernel32.NewProc("K32GetProcessMemoryInfo")
)

type memoryStatusEx struct {
	length               uint32
	memoryLoad           uint32
	ullTotalPhys         uint64
	ullAvailPhys         uint64
	ullTotalPageFile     uint64
	ullAvailPageFile     uint64
	ullTotalVirtual      uint64
	ullAvailVirtual      uint64
	ullAvailExtendedVirt uint64
}

type processMemoryCounters struct {
	cb                         uint32
	pageFaultCount             uint32
	peakWorkingSetSize         uintptr
	workingSetSize             uintptr
	quotaPeakPagedPoolUsage    uintptr
	quotaPagedPoolUsage        uintptr
	quotaPeakNonPagedPoolUsage uintptr
	quotaNonPagedPoolUsage     uintptr
	pagefileUsage              uintptr
	peakPagefileUsage          uintptr
}

func detectPlatformQuota() automem.Quota {
	sysTotal, sysAvail := readWindowsSystemMemory()
	rss := readWindowsWorkingSet()
	if jobLimit := readWindowsJobMemoryLimit(); jobLimit > 0 && (sysTotal == 0 || jobLimit < sysTotal) {
		avail := jobLimit - int64(rss)
		if avail < 0 {
			avail = 0
		}
		return automem.Quota{
			AvailBytes:       avail,
			LimitBytes:       jobLimit,
			Source:           automem.SourceJobObject,
			SystemTotalBytes: sysTotal,
			UsageBytes:       int64(rss),
		}
	}
	if sysTotal > 0 {
		return automem.Quota{
			AvailBytes:       sysAvail,
			LimitBytes:       sysTotal,
			Source:           automem.SourceSystem,
			SystemTotalBytes: sysTotal,
			UsageBytes:       int64(rss),
		}
	}
	return automem.Quota{Source: automem.SourceNone}
}

func isRAMBackedDir(string) bool                                     { return false }
func newPlatformHostAvailReader(automem.Quota) func() (uint64, bool) { return nil }

func newPlatformOSUsageReader(automem.Quota) func() (uint64, uint64) {
	if err := procGetProcessMemoryInfo.Find(); err != nil {
		return nil
	}
	procHandle := windows.CurrentProcess()
	return func() (uint64, uint64) {
		var pmc processMemoryCounters
		pmc.cb = uint32(unsafe.Sizeof(pmc))
		r1, _, _ := procGetProcessMemoryInfo.Call(uintptr(procHandle), uintptr(unsafe.Pointer(&pmc)), uintptr(pmc.cb))
		if r1 == 0 {
			return 0, 0
		}
		ws := uint64(pmc.workingSetSize)
		return ws, ws
	}
}

func readWindowsJobMemoryLimit() int64 {
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	var retLen uint32
	if err := windows.QueryInformationJobObject(0, jobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), &retLen); err != nil {
		return 0
	}
	flags := info.BasicLimitInformation.LimitFlags
	var minLimit uint64
	if flags&jobObjectLimitJobMemory != 0 && info.JobMemoryLimit > 0 {
		minLimit = uint64(info.JobMemoryLimit)
	}
	if flags&jobObjectLimitProcessMemory != 0 && info.ProcessMemoryLimit > 0 {
		pl := uint64(info.ProcessMemoryLimit)
		if minLimit == 0 || pl < minLimit {
			minLimit = pl
		}
	}
	if minLimit == 0 || minLimit >= uint64(automem.UnlimitedThreshold) {
		return 0
	}
	return int64(minLimit)
}

func readWindowsSystemMemory() (totalBytes, availBytes int64) {
	if err := procGlobalMemoryStatusEx.Find(); err != nil {
		return 0, 0
	}
	var ms memoryStatusEx
	ms.length = uint32(unsafe.Sizeof(ms))
	r1, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&ms)))
	if r1 == 0 || ms.ullTotalPhys == 0 || ms.ullTotalPhys >= uint64(automem.UnlimitedThreshold) {
		return 0, 0
	}
	return int64(ms.ullTotalPhys), int64(ms.ullAvailPhys)
}

func readWindowsWorkingSet() uint64 {
	if err := procGetProcessMemoryInfo.Find(); err != nil {
		return 0
	}
	var pmc processMemoryCounters
	pmc.cb = uint32(unsafe.Sizeof(pmc))
	r1, _, _ := procGetProcessMemoryInfo.Call(uintptr(windows.CurrentProcess()), uintptr(unsafe.Pointer(&pmc)), uintptr(pmc.cb))
	if r1 == 0 {
		return 0
	}
	return uint64(pmc.workingSetSize)
}
