// Package automem provides cross-platform, container-aware (Linux cgroups v1/v2,
// Windows Job Objects) and host-aware (Linux procfs/sysinfo, macOS/BSD sysctl,
// Windows GlobalMemoryStatusEx) Go memory governance across three layers:
//
//  1. Runtime configuration: automatic GOMEMLIMIT & GOGC tuning from container
//     or system quotas (inspired by KimMachineGun/automemlimit), with explicit
//     off-heap/CGO reserve deduction and 32-bit address-space clamping.
//  2. Application primitives: context-aware concurrency semaphores, lock-free
//     admission gates, byte-level cache budgets, and capacity-capped buffer
//     pools that discard oversized (>64 KiB) allocations.
//  3. Real-RSS / container watermark self-protection: periodic
//     polling with Normal (<70%), Warning (70%–85%), and Danger (>85% fast-fail)
//     states, plus automatic atomic pprof heap snapshot capture above 80% usage.
package automem

import (
	"bufio"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
)

// UnlimitedThreshold treats cgroup/OS memory limits at or above 1 EiB as unlimited.
const UnlimitedThreshold int64 = 1 << 60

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

// DefaultProcRoot and DefaultCgroupRoot locate standard Linux proc/cgroup mounts.
const (
	DefaultProcRoot   = defaultProcRoot
	DefaultCgroupRoot = defaultCgroupRoot
)

const (
	// cgroupUnlimitedThreshold treats cgroup limit values at or above 1 EiB
	// (such as math.MaxInt64 rounded down to page size on Linux) as unlimited.
	cgroupUnlimitedThreshold int64 = 1 << 60

	defaultCgroupRoot = "/sys/fs/cgroup"
	defaultProcRoot   = "/proc"
)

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

// ParseCgroupBytes parses a single-value cgroup byte file such as memory.max,
// memory.current, memory.limit_in_bytes, or memory.usage_in_bytes.
// It returns (0, false) when the value is "max", non-positive, or >= 1 EiB.
func ParseCgroupBytes(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "max" {
		return 0, false
	}
	if nl := strings.IndexByte(s, '\n'); nl >= 0 {
		s = strings.TrimSpace(s[:nl])
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil || v == 0 || v >= uint64(cgroupUnlimitedThreshold) {
		return 0, false
	}
	return int64(v), true
}

// ParseCgroupStatValue extracts a named uint64 counter (such as
// "hierarchical_memory_limit" or "inactive_file") from memory.stat content.
func ParseCgroupStatValue(content, key string) (int64, bool) {
	scanner := bufio.NewScanner(strings.NewReader(content))
	prefix := key + " "
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		valStr := strings.TrimSpace(line[len(prefix):])
		v, err := strconv.ParseUint(valStr, 10, 64)
		if err != nil || v == 0 || v >= uint64(cgroupUnlimitedThreshold) {
			return 0, false
		}
		return int64(v), true
	}
	return 0, false
}

// ParseProcMemInfoBytes extracts MemTotal and MemAvailable (in bytes) from
// Linux /proc/meminfo text. When MemAvailable is absent on older kernels,
// MemFree + Buffers + Cached is used as a conservative approximation.
func ParseProcMemInfoBytes(content string) (totalBytes, availBytes int64, ok bool) {
	var buffersKB, cachedKB, freeKB int64
	hasAvail := false
	scanner := bufio.NewScanner(strings.NewReader(content))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		var target *int64
		switch {
		case strings.HasPrefix(line, "MemTotal:"):
			target = &totalBytes
		case strings.HasPrefix(line, "MemAvailable:"):
			target = &availBytes
		case strings.HasPrefix(line, "MemFree:"):
			target = &freeKB
		case strings.HasPrefix(line, "Buffers:"):
			target = &buffersKB
		case strings.HasPrefix(line, "Cached:"):
			target = &cachedKB
		default:
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil && kb >= 0 && kb <= math.MaxInt64/1024 {
				*target = kb * 1024
				if target == &availBytes {
					hasAvail = true
				}
			}
		}
	}
	if !hasAvail && totalBytes > 0 {
		availBytes = min(freeKB, totalBytes)
		availBytes += min(buffersKB, totalBytes-availBytes)
		availBytes += min(cachedKB, totalBytes-availBytes)
	}
	return totalBytes, min(availBytes, totalBytes), totalBytes > 0
}

// ParseProcSelfCgroup parses /proc/self/cgroup and returns the unified v2 path
// (if present) and/or the v1 "memory" controller relative path.
func ParseProcSelfCgroup(content string) (v2Path, v1MemPath string, hasV2, hasV1 bool) {
	scanner := bufio.NewScanner(strings.NewReader(content))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		hierID, controllers, cgPath := parts[0], parts[1], parts[2]
		if hierID == "0" && controllers == "" {
			v2Path = cgPath
			hasV2 = true
			continue
		}
		for _, ctrl := range strings.Split(controllers, ",") {
			if ctrl == "memory" {
				v1MemPath = cgPath
				hasV1 = true
				break
			}
		}
	}
	return v2Path, v1MemPath, hasV2, hasV1
}

func ancestorDirs(baseRoot, leafDir string) []string {
	cleanBase := filepath.Clean(baseRoot)
	cur := filepath.Clean(leafDir)
	if rel, err := filepath.Rel(cleanBase, cur); err != nil || !filepath.IsLocal(rel) {
		return nil
	}
	var dirs []string
	for {
		dirs = append(dirs, cur)
		if cur == cleanBase {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return dirs
}

func clampToSystemTotal(limit, sysTotal int64) (int64, bool) {
	if limit <= 0 || limit >= cgroupUnlimitedThreshold {
		return 0, false
	}
	if sysTotal > 0 && limit >= sysTotal {
		return 0, false
	}
	return limit, true
}

func joinSubPath(baseRoot, relPath string) string {
	trimmed := strings.Trim(relPath, "/\\")
	if trimmed == "" || trimmed == "." {
		return filepath.Clean(baseRoot)
	}
	rel := filepath.FromSlash(trimmed)
	if !filepath.IsLocal(rel) {
		return ""
	}
	return filepath.Join(baseRoot, rel)
}

func readCgroupUintFile(path string) (int64, bool) {
	var buf [64]byte
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	n, _ := f.Read(buf[:])
	_ = f.Close()
	if n <= 0 {
		return 0, false
	}
	return ParseCgroupBytes(string(buf[:n]))
}

func readCgroupStatKeyZeroAlloc(statFile, key string) (uint64, bool) {
	if statFile == "" || key == "" {
		return 0, false
	}
	var buf [4096]byte
	f, err := os.Open(statFile)
	if err != nil {
		return 0, false
	}
	n, _ := f.Read(buf[:])
	_ = f.Close()
	if n <= 0 {
		return 0, false
	}
	keyLen := len(key)
	lineStart := 0
	for i := 0; i <= n; i++ {
		if i < n && buf[i] != '\n' {
			continue
		}
		lineLen := i - lineStart
		if lineLen > keyLen+1 && buf[lineStart+keyLen] == ' ' {
			match := true
			for k := 0; k < keyLen; k++ {
				if buf[lineStart+k] != key[k] {
					match = false
					break
				}
			}
			if match {
				return parseCounter(buf[lineStart+keyLen+1 : i])
			}
		}
		lineStart = i + 1
	}
	return 0, false
}

func readCgroupWorkingSetZeroAlloc(usageFile, statFile, inactiveKey string) (workingSet, totalUsage uint64, ok bool) {
	usage, ok := readCgroupUsageZeroAlloc(usageFile)
	if !ok {
		return 0, 0, false
	}
	if statFile == "" || inactiveKey == "" {
		return usage, usage, true
	}
	if inactive, hasStat := readCgroupStatKeyZeroAlloc(statFile, inactiveKey); hasStat && usage > inactive {
		return usage - inactive, usage, true
	}
	return usage, usage, true
}

func readCgroupUsageZeroAlloc(path string) (uint64, bool) {
	var buf [64]byte
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	n, _ := f.Read(buf[:])
	_ = f.Close()
	if n <= 0 {
		return 0, false
	}
	if n == len(buf) {
		return 0, false
	}
	return parseCounter(buf[:n])
}

// parseCounter reads exactly one unsigned ASCII decimal counter, allowing
// whitespace but never accepting a numeric fragment of malformed input.
func parseCounter(raw []byte) (uint64, bool) {
	isSpace := func(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }
	for len(raw) > 0 && isSpace(raw[0]) {
		raw = raw[1:]
	}
	for len(raw) > 0 && isSpace(raw[len(raw)-1]) {
		raw = raw[:len(raw)-1]
	}
	if len(raw) == 0 {
		return 0, false
	}
	var v uint64
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, false
		}
		digit := uint64(c - '0')
		if v > (math.MaxUint64-digit)/10 {
			return 0, false
		}
		v = v*10 + digit
	}
	return v, true
}

func readCgroupV1Quota(cgroupRoot, relPath string, sysTotal int64) (Quota, bool) {
	v1Base := filepath.Join(cgroupRoot, "memory")
	leaf := resolveCgroupLeaf(v1Base, relPath, "memory.limit_in_bytes")
	if leaf == "" {
		leaf = resolveCgroupLeaf(cgroupRoot, relPath, "memory.limit_in_bytes")
		if leaf == "" {
			return Quota{}, false
		}
		v1Base = cgroupRoot
	}

	return readCgroupQuota(v1Base, leaf, SourceCgroupV1, sysTotal)
}

func readCgroupV2Quota(cgroupRoot, relPath string, sysTotal int64) (Quota, bool) {
	leaf := resolveCgroupLeaf(cgroupRoot, relPath, "memory.current")
	if leaf == "" {
		leaf = resolveCgroupLeaf(cgroupRoot, relPath, "memory.max")
		if leaf == "" {
			return Quota{}, false
		}
	}

	return readCgroupQuota(cgroupRoot, leaf, SourceCgroupV2, sysTotal)
}

type cgroupLevel struct {
	limit               int64
	usageFile, statFile string
}

func cgroupLevels(root, leaf string, source QuotaSource) []cgroupLevel {
	limitName, usageName := "memory.max", "memory.current"
	if source == SourceCgroupV1 {
		limitName, usageName = "memory.limit_in_bytes", "memory.usage_in_bytes"
	}
	var levels []cgroupLevel
	for _, dir := range ancestorDirs(root, leaf) {
		limit, _ := readCgroupUintFile(filepath.Join(dir, limitName))
		stat := filepath.Join(dir, "memory.stat")
		if source == SourceCgroupV1 {
			if data, err := os.ReadFile(stat); err == nil {
				if inherited, ok := ParseCgroupStatValue(string(data), "hierarchical_memory_limit"); ok && (limit == 0 || inherited < limit) {
					limit = inherited
				}
			}
		}
		if limit > 0 || len(levels) == 0 {
			levels = append(levels, cgroupLevel{limit, filepath.Join(dir, usageName), stat})
		}
	}
	return levels
}

func readCgroupQuota(root, leaf string, source QuotaSource, sysTotal int64) (Quota, bool) {
	levels := cgroupLevels(root, leaf, source)
	if len(levels) == 0 {
		return Quota{}, false
	}
	q := Quota{Source: source, CgroupRoot: root, CgroupPath: leaf, UsageFile: levels[0].usageFile, StatFile: levels[0].statFile}
	q.UsageBytes, _ = readCgroupUintFile(q.UsageFile)
	// Leaf usage is a lower bound when an ancestor's counter is unavailable.
	q.AvailBytes = cgroupUnlimitedThreshold
	for _, level := range levels {
		limit, ok := clampToSystemTotal(level.limit, sysTotal)
		if !ok {
			continue
		}
		if q.LimitBytes == 0 || limit < q.LimitBytes {
			q.LimitBytes = limit
		}
		usage := q.UsageBytes
		if level.usageFile != q.UsageFile {
			parent, _ := readCgroupUintFile(level.usageFile)
			usage = max(usage, parent)
		}
		q.AvailBytes = min(q.AvailBytes, max(0, limit-usage))
	}
	if q.LimitBytes == 0 {
		return Quota{}, false
	}
	return q, true
}

func readProcMemInfo(path string) (totalBytes, availBytes int64, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	return ParseProcMemInfoBytes(string(data))
}

func readProcSelfRSS(procRoot string) int64 {
	rss, ok := readProcSelfRSSZeroAlloc(filepath.Join(procRoot, "self", "statm"), int64(os.Getpagesize()))
	if !ok || rss > math.MaxInt64 {
		return 0
	}
	return int64(rss)
}

func readProcSelfPrivateRSSZeroAlloc(statmPath string, pageSize int64) (privateBytes, totalRSS uint64, ok bool) {
	if pageSize <= 0 {
		pageSize = 4096
	}
	var buf [128]byte
	f, err := os.Open(statmPath)
	if err != nil {
		return 0, 0, false
	}
	n, _ := f.Read(buf[:])
	_ = f.Close()
	if n <= 0 {
		return 0, 0, false
	}
	var fields [3]uint64
	if !parseStatmFields(buf[:n], fields[:], n < len(buf)) {
		return 0, 0, false
	}
	resident, shared := fields[1], fields[2]
	if resident > math.MaxUint64/uint64(pageSize) {
		return 0, 0, false
	}
	totalRSS = resident * uint64(pageSize)
	if resident > shared {
		privateBytes = (resident - shared) * uint64(pageSize)
	}
	return privateBytes, totalRSS, true
}

func readProcSelfRSSZeroAlloc(statmPath string, pageSize int64) (uint64, bool) {
	if pageSize <= 0 {
		pageSize = 4096
	}
	var buf [128]byte
	f, err := os.Open(statmPath)
	if err != nil {
		return 0, false
	}
	n, _ := f.Read(buf[:])
	_ = f.Close()
	if n <= 0 {
		return 0, false
	}
	var fields [2]uint64
	if !parseStatmFields(buf[:n], fields[:], n < len(buf)) || fields[1] > math.MaxUint64/uint64(pageSize) {
		return 0, false
	}
	return fields[1] * uint64(pageSize), true
}

// parseStatmFields decodes the required leading fields without allocating;
// a truncated final token cannot be interpreted as a complete counter.
func parseStatmFields(raw []byte, fields []uint64, complete bool) bool {
	isSpace := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
	for i := range fields {
		for len(raw) > 0 && isSpace(raw[0]) {
			raw = raw[1:]
		}
		end := 0
		for end < len(raw) && !isSpace(raw[end]) {
			end++
		}
		if end == len(raw) && !complete {
			return false
		}
		v, ok := parseCounter(raw[:end])
		if !ok {
			return false
		}
		fields[i] = v
		raw = raw[end:]
	}
	return true
}

func resolveCgroupLeaf(baseRoot, relPath, probeFile string) string {
	candidate := joinSubPath(baseRoot, relPath)
	if candidate != "" && candidate != filepath.Clean(baseRoot) {
		if _, err := os.Stat(filepath.Join(candidate, probeFile)); err == nil {
			return candidate
		}
	}
	// In container cgroup namespaces, /proc/self/cgroup may expose the host-side
	// sub-path while the container's own cgroup is bind-mounted at baseRoot.
	if _, err := os.Stat(filepath.Join(baseRoot, probeFile)); err == nil {
		return filepath.Clean(baseRoot)
	}
	return ""
}

func parseMeminfoKeyKB(line []byte, key string) (uint64, bool) {
	klen := len(key)
	if len(line) <= klen {
		return 0, false
	}
	for i := 0; i < klen; i++ {
		if line[i] != key[i] {
			return 0, false
		}
	}
	i := klen
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	end := i
	for end < len(line) && line[end] != ' ' && line[end] != '\t' && line[end] != '\r' {
		end++
	}
	val, ok := parseCounter(line[i:end])
	return val, ok && val <= math.MaxUint64/1024
}

func readHostMemAvailableZeroAlloc(meminfoPath string) (uint64, bool) {
	var buf [1024]byte
	f, err := os.Open(meminfoPath)
	if err != nil {
		return 0, false
	}
	n, _ := f.Read(buf[:])
	_ = f.Close()
	if n <= 0 {
		return 0, false
	}
	var buffersKB, cachedKB, freeKB uint64
	for i := 0; i < n; {
		end := i
		for end < n && buf[end] != '\n' {
			end++
		}
		line := buf[i:end]
		i = end + 1
		if kb, ok := parseMeminfoKeyKB(line, "MemAvailable:"); ok {
			return kb * 1024, true
		}
		if kb, ok := parseMeminfoKeyKB(line, "MemFree:"); ok {
			freeKB = kb
		} else if kb, ok := parseMeminfoKeyKB(line, "Buffers:"); ok {
			buffersKB = kb
		} else if kb, ok := parseMeminfoKeyKB(line, "Cached:"); ok {
			cachedKB = kb
		}
	}
	const maxKB = math.MaxUint64 / 1024
	if freeKB > maxKB-buffersKB || freeKB+buffersKB > maxKB-cachedKB {
		return 0, false
	}
	sum := freeKB + buffersKB + cachedKB
	return sum * 1024, sum > 0
}
