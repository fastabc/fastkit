package automem

import (
	"bufio"
	"bytes"
	"math"
	"os"
	"strconv"
	"strings"
)

// ParseProcMemInfoBytes extracts MemTotal and MemAvailable (in bytes) from
// Linux /proc/meminfo text. When MemAvailable is absent on older kernels,
// MemFree + Buffers + Cached is used as a conservative approximation.
func ParseProcMemInfoBytes(content string) (totalBytes, availBytes int64, ok bool) {
	var buffersBytes, cachedBytes, freeBytes int64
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
			target = &freeBytes
		case strings.HasPrefix(line, "Buffers:"):
			target = &buffersBytes
		case strings.HasPrefix(line, "Cached:"):
			target = &cachedBytes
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
		availBytes = min(freeBytes, totalBytes)
		availBytes += min(buffersBytes, totalBytes-availBytes)
		availBytes += min(cachedBytes, totalBytes-availBytes)
	}
	return totalBytes, min(availBytes, totalBytes), totalBytes > 0
}

func readProcMemInfo(path string) (totalBytes, availBytes int64, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, false
	}
	return ParseProcMemInfoBytes(string(data))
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
	var buf [1024 + 1]byte
	n, complete := readSample(meminfoPath, buf[:])
	if !complete {
		n = bytes.LastIndexByte(buf[:n], '\n') + 1
	}
	if n <= 0 {
		return 0, false
	}
	var buffersKB, cachedKB, freeKB uint64
	var hasFree, hasBuffers, hasCached bool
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
			freeKB, hasFree = kb, true
		} else if kb, ok := parseMeminfoKeyKB(line, "Buffers:"); ok {
			buffersKB, hasBuffers = kb, true
		} else if kb, ok := parseMeminfoKeyKB(line, "Cached:"); ok {
			cachedKB, hasCached = kb, true
		}
	}
	const maxKB = math.MaxUint64 / 1024
	if freeKB > maxKB-buffersKB || freeKB+buffersKB > maxKB-cachedKB {
		return 0, false
	}
	sum := freeKB + buffersKB + cachedKB
	// Zero is a valid exhaustion signal when the complete fallback is present.
	return sum * 1024, sum > 0 || hasFree && hasBuffers && hasCached
}
