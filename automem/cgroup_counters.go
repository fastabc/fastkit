package automem

import (
	"bytes"
	"math"
)

func readCgroupStatKeyZeroAlloc(statFile, key string) (uint64, bool) {
	if statFile == "" || key == "" {
		return 0, false
	}
	var buf [4096 + 1]byte
	n, complete := readSample(statFile, buf[:])
	if !complete {
		n = bytes.LastIndexByte(buf[:n], '\n') + 1
	}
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
	if inactive, hasStat := readCgroupStatKeyZeroAlloc(statFile, inactiveKey); hasStat {
		// Counters are sampled separately; reclaimable pages may meet or exceed
		// the earlier usage sample. Working set saturates at zero, not full usage.
		return usage - min(usage, inactive), usage, true
	}
	return usage, usage, true
}

func readCgroupUsageZeroAlloc(path string) (uint64, bool) {
	var buf [64 + 1]byte
	n, complete := readSample(path, buf[:])
	if n <= 0 || !complete {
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
