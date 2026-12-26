package automem

import (
	"bufio"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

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
	if n <= 0 || n == len(buf) {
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
