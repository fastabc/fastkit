package automem

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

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
	if err != nil || v == 0 || v >= uint64(UnlimitedThreshold) {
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
		if err != nil || v == 0 || v >= uint64(UnlimitedThreshold) {
			return 0, false
		}
		return int64(v), true
	}
	return 0, false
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

type cgroupLevel struct {
	limit               int64
	usageFile, statFile string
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
	if limit <= 0 || limit >= UnlimitedThreshold {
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
	q.AvailBytes = UnlimitedThreshold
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
