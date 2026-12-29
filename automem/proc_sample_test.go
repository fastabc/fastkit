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

func TestSetMonitorForwarding(t *testing.T) {
	var g *Gate
	g.SetMonitor(nil)
	g = NewGate(1, nil)
	for _, m := range []*Monitor{new(Monitor), new(Monitor), nil} {
		g.SetMonitor(m)
		if g.Monitor() != m {
			t.Fatal("unexpected monitor")
		}
	}
}
