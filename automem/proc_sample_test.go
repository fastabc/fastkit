package automem

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProcCounterBoundaries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sample")
	write := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		size int
		key  string
		read func() (uint64, bool)
		want uint64
	}{
		{4096, "inactive_file ", func() (uint64, bool) { return readCgroupStatKeyZeroAlloc(path, "inactive_file") }, 1234},
		{1024, "MemAvailable: ", func() (uint64, bool) { return ReadHostMemAvailableZeroAlloc(path) }, 1234 * 1024},
	} {
		for _, delta := range []int{-1, 0, 1, 3} {
			write(strings.Repeat("\n", tc.size-len(tc.key)-4+delta) + tc.key + "1234")
			got, ok := tc.read()
			if delta <= 0 && (!ok || got != tc.want) || delta > 0 && ok {
				t.Fatalf("%s delta %d got %d %v", tc.key, delta, got, ok)
			}
		}
	}
	write("MemFree: 1 kB\nBuffers: 2 kB\nCached: 3 kB")
	if got, ok := ReadHostMemAvailableZeroAlloc(path); !ok || got != 6*1024 {
		t.Fatal(got, ok)
	}
	write(strings.Repeat(" ", 125) + "1 12345")
	if _, ok := readProcSelfRSSZeroAlloc(path, 1); ok {
		t.Fatal("partial RSS")
	}
	write(strings.Repeat(" ", 123) + "1 7 234")
	if _, _, ok := ReadProcSelfPrivateRSSZeroAlloc(path, 1); ok {
		t.Fatal("partial shared count")
	}
	write(strings.Repeat(" ", 62) + "12")
	if v, ok := readCgroupUsageZeroAlloc(path); !ok || v != 12 {
		t.Fatal(v, ok)
	}
	write(strings.Repeat(" ", 62) + "123")
	if _, ok := readCgroupUsageZeroAlloc(path); ok {
		t.Fatal("partial usage")
	}
}

func TestProcCounterShortRead(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()
	if _, err := w.WriteString("12"); err != nil {
		t.Fatal(err)
	}
	var buf [5]byte
	go func() { _, _ = w.WriteString("34"); _ = w.Close() }()
	if n, ok := readSampleFile(r, buf[:]); !ok || string(buf[:n]) != "1234" {
		t.Fatal(n, ok)
	}
}

func BenchmarkParseProcCounter(b *testing.B) {
	raw := []byte("123456789\n")
	for b.Loop() {
		if got, ok := parseCounter(raw); !ok || got != 123456789 {
			b.Fatal(got)
		}
	}
}

func TestCgroupWorkingSet(t *testing.T) {
	dir := t.TempDir()
	usage, stat := filepath.Join(dir, "memory.current"), filepath.Join(dir, "memory.stat")
	if err := os.WriteFile(usage, []byte("95\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		stat string
		want uint64
	}{
		{"inactive_file 0", 95}, {"inactive_file 15", 80}, {"inactive_file 95", 0},
		{"inactive_file 100", 0}, {"inactive_file invalid", 95}, {"active_file 95", 95},
	} {
		if err := os.WriteFile(stat, []byte(tc.stat), 0600); err != nil {
			t.Fatal(err)
		}
		got, total, ok := ReadCgroupWorkingSetZeroAlloc(usage, stat, "inactive_file")
		if !ok || total != 95 || got != tc.want {
			t.Errorf("%q: working set=%d total=%d ok=%t; want %d/95/true", tc.stat, got, total, ok, tc.want)
		}
	}
}

func TestHostAvailFallbackAtZero(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meminfo")
	for _, tc := range []struct {
		input string
		ok    bool
	}{
		{"MemFree: 0 kB\nBuffers: 0 kB\nCached: 0 kB\n", true},
		{"MemAvailable: 0 kB\n", true},
		{"MemTotal: 100 kB\nSomethingElse: 0 kB\n", false},
		{"MemFree: 0 kB\nCached: 0 kB\n", false},
	} {
		if err := os.WriteFile(path, []byte(tc.input), 0600); err != nil {
			t.Fatal(err)
		}
		got, ok := ReadHostMemAvailableZeroAlloc(path)
		if got != 0 || ok != tc.ok {
			t.Errorf("input %q reported %d/%t; want 0/%t", tc.input, got, ok, tc.ok)
		}
	}
}
