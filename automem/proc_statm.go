package automem

import (
	"math"
	"os"
	"path/filepath"
)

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
	var buf [128 + 1]byte
	n, complete := readSample(statmPath, buf[:])
	if n <= 0 {
		return 0, 0, false
	}
	var fields [3]uint64
	if !parseStatmFields(buf[:n], fields[:], complete) {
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
	var buf [128 + 1]byte
	n, complete := readSample(statmPath, buf[:])
	if n <= 0 {
		return 0, false
	}
	var fields [2]uint64
	if !parseStatmFields(buf[:n], fields[:], complete) || fields[1] > math.MaxUint64/uint64(pageSize) {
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
