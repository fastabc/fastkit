package automem

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestByteBudgetOverflow(t *testing.T) {
	b := NewByteBudget(math.MaxInt64 - 1)
	if !b.TryAdd(math.MaxInt64 - 2) {
		t.Fatal("initial reservation failed")
	}
	if b.TryAdd(10) || b.UsedBytes() != math.MaxInt64-2 {
		t.Fatal("overflowing reservation admitted or changed accounting")
	}
	if got := b.ForceAdd(10); got != 1 || b.UsedBytes() != math.MaxInt64 {
		t.Fatalf("forced accounting did not saturate: over=%d used=%d", got, b.UsedBytes())
	}
	b.Release(math.MaxInt64)
	if b.UsedBytes() != 0 {
		t.Fatal("saturated budget did not release")
	}
	b.SetMaxBytes(0)
	if !b.TryAdd(math.MaxInt64) || b.TryAdd(1) || b.UsedBytes() != math.MaxInt64 {
		t.Fatal("unlimited budget overflow lost accounting")
	}
}

func TestMonitorArithmeticAndThresholds(t *testing.T) {
	var used uint64 = 1 << 63
	cfg := MonitorConfig{LimitBytes: 100, ReadOSUsed: func() uint64 { return used }, ReadRtUsed: func() uint64 { return 0 }, FreeOS: func() {}}
	m := NewMonitor(cfg)
	if got := m.CheckOnce(); got != StateDanger {
		t.Errorf("overflowing sample entered %v instead of danger", got)
	}
	cfg.WarningPct, cfg.DangerPct = 3, 5
	used = 4
	m = NewMonitor(cfg)
	if got := m.CheckOnce(); got != StateWarning {
		t.Fatalf("expected warning, got %v", got)
	}
	used = 0
	if got := m.CheckOnce(); got != StateNormal {
		t.Error("small threshold must recover to normal")
	}
	cfg.WarningPct, cfg.DangerPct = 95, 0
	used = 90
	m = NewMonitor(cfg)
	if got := m.CheckOnce(); got != StateNormal {
		t.Errorf("default danger inverted configured warning: %v", got)
	}
}

func TestCgroupRootBounds(t *testing.T) {
	dir := t.TempDir()
	proc, cgroup, outside := filepath.Join(dir, "proc"), filepath.Join(dir, "cgroup"), filepath.Join(dir, "cgroup-other")
	for _, p := range []string{filepath.Join(proc, "self"), cgroup, outside} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for file, body := range map[string]string{
		filepath.Join(proc, "self", "cgroup"):    "0::/../cgroup-other\n",
		filepath.Join(outside, "memory.max"):     "1024\n",
		filepath.Join(outside, "memory.current"): "100\n",
	} {
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if q := DetectQuotaFromRoots(proc, cgroup); q.IsCgroup() {
		t.Errorf("escaped cgroup root: %+v", q)
	}
	if dirs := ancestorDirs(cgroup, filepath.Join(outside, "nested")); len(dirs) != 0 {
		t.Errorf("sibling paths are not descendants: %v", dirs)
	}
	// An explicit, inconsistent Quota must not panic when constructing a Monitor.
	NewMonitor(MonitorConfig{Quota: Quota{Source: SourceCgroupV2, CgroupRoot: cgroup, CgroupPath: outside, UsageFile: filepath.Join(outside, "memory.current")}})
}
func TestMalformedCgroupCounter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.current")
	for _, raw := range []string{"-1", "oops100", "18446744073709551616", "1 garbage", "1 2"} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if v, ok := readCgroupUsageZeroAlloc(path); ok {
			t.Errorf("counter %q incorrectly read as %d", raw, v)
		}
	}
	if err := os.WriteFile(path, []byte("0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if v, ok := readCgroupUsageZeroAlloc(path); !ok || v != 0 {
		t.Fatal("zero counter must be valid")
	}
}

func TestProcCounterOverflow(t *testing.T) {
	dir := t.TempDir()
	statm := filepath.Join(dir, "statm")
	for _, raw := range []string{"1 18446744073709551616 0\n", "1 4503599627370496 0\n", "1 10 2garbage"} {
		if err := os.WriteFile(statm, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if private, rss, ok := ReadProcSelfPrivateRSSZeroAlloc(statm, 4096); ok {
			t.Errorf("%q accepted private=%d rss=%d", raw, private, rss)
		}
	}
	if _, _, ok := ParseProcMemInfoBytes("MemTotal: 18014398509481985 kB\n"); ok {
		t.Error("overflowing host total was accepted")
	}
	if _, avail, ok := ParseProcMemInfoBytes("MemTotal: 100 kB\nMemAvailable: invalid\nMemFree: 10 kB\n"); !ok || avail != 10*1024 {
		t.Errorf("malformed availability suppressed valid fallback: %d,%t", avail, ok)
	}
	meminfo := filepath.Join(dir, "meminfo")
	if err := os.WriteFile(meminfo, []byte("MemAvailable: 18014398509481984 kB\nMemFree: 10 kB\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if avail, ok := ReadHostMemAvailableZeroAlloc(meminfo); !ok || avail != 10*1024 {
		t.Errorf("overflowing availability suppressed fallback: %d,%t", avail, ok)
	}
}

func TestSnapshotExcludesInFlightSample(t *testing.T) {
	used := uint64(10)
	entered, release := make(chan struct{}), make(chan struct{})
	m := NewMonitor(MonitorConfig{
		LimitBytes: 100, ReadOSUsed: func() uint64 { return used }, ReadRtUsed: func() uint64 { return 0 },
		HostAvailWarningBytes: 1, FreeOS: func() {}, ReadHostAvail: func() (uint64, bool) {
			if used == 95 {
				close(entered)
				<-release
			}
			return 100, true
		},
	})
	m.CheckOnce()
	before := m.Snapshot()
	if before.UsagePct != 10 || before.State != StateNormal {
		t.Fatal(before)
	}
	used = 95
	done := make(chan struct{})
	go func() { defer close(done); m.CheckOnce() }()
	<-entered
	during := m.Snapshot()
	close(release)
	<-done
	after := m.Snapshot()
	if during != before {
		t.Fatalf("torn snapshot: before=%+v during=%+v", before, during)
	}
	if after.InUseBytes != 95 || after.UsagePct != 95 || after.State != StateDanger || after.ReliefTotal != 1 {
		t.Fatalf("new snapshot: %+v", after)
	}
}
