package automem

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCgroupV2DetectionAndAutoTune(t *testing.T) {
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	cg := filepath.Join(root, "cgroup")
	if err := os.MkdirAll(filepath.Join(proc, "self"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cg, "pod", "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(proc, "meminfo"), []byte("MemTotal:       4194304 kB\nMemAvailable:   2097152 kB\n"), 0o600)
	_ = os.WriteFile(filepath.Join(proc, "self", "cgroup"), []byte("0::/pod/app\n"), 0o600)
	_ = os.WriteFile(filepath.Join(cg, "pod", "memory.max"), []byte("536870912\n"), 0o600)
	_ = os.WriteFile(filepath.Join(cg, "pod", "app", "memory.max"), []byte("max\n"), 0o600)
	_ = os.WriteFile(filepath.Join(cg, "pod", "app", "memory.current"), []byte("134217728\n"), 0o600)

	q := DetectQuotaFromRoots(proc, cg)
	if q.Source != SourceCgroupV2 || q.LimitBytes != 536870912 || q.UsageBytes != 134217728 {
		t.Fatalf("unexpected quota: %+v", q)
	}
	res := AutoTune(
		WithApplyRuntime(false),
		WithProvider(func() Quota { return q }),
		WithContainerRatio(0.80),
	)
	if res.LimitBytes != 429496729 {
		t.Fatalf("LimitBytes = %d, want 429496729", res.LimitBytes)
	}
}

func TestByteBudgetGateSemaphoreAndMonitor(t *testing.T) {
	bb := NewByteBudget(100)
	if !bb.TryAdd(60) || bb.TryAdd(50) {
		t.Fatal("ByteBudget TryAdd mismatch")
	}
	if over := bb.ForceAdd(60); over != 20 {
		t.Fatalf("ForceAdd over = %d, want 20", over)
	}
	bb.Release(1000)
	if bb.UsedBytes() != 0 {
		t.Fatalf("UsedBytes after Release = %d, want 0", bb.UsedBytes())
	}

	var rtUsed uint64 = 90
	mon := NewMonitor(MonitorConfig{
		LimitBytes: 100,
		ReadRtUsed: func() uint64 { return rtUsed },
		FreeOS:     func() {},
	})
	if st := mon.CheckOnce(); st != StateDanger || !mon.IsDanger() {
		t.Fatalf("CheckOnce = %s, want danger", st)
	}
	gate := NewGate(4, mon)
	if err := gate.Admit(); !errors.Is(err, ErrMemoryDanger) {
		t.Fatalf("Admit = %v, want ErrMemoryDanger", err)
	}
	sem := NewSemaphore(1, mon)
	if err := sem.Acquire(context.Background()); !errors.Is(err, ErrMemoryDanger) {
		t.Fatalf("Semaphore Acquire = %v, want ErrMemoryDanger", err)
	}
	rtUsed = 50
	if st := mon.CheckOnce(); st != StateNormal {
		t.Fatalf("recovery CheckOnce = %s, want normal", st)
	}
}

type fakeProber struct{ q Quota }

func (f fakeProber) DetectPlatformQuota() Quota                                 { return f.q }
func (f fakeProber) IsRAMBackedDir(string) bool                                 { return true }
func (f fakeProber) NewHostAvailReader(Quota) func() (uint64, bool)             { return nil }
func (f fakeProber) NewOSUsageReader(Quota) func() (workingSet, totalRSS uint64) { return nil }

func TestRegisterPlatformProber(t *testing.T) {
	defer RegisterPlatformProber(nil)
	RegisterPlatformProber(fakeProber{q: Quota{LimitBytes: 128 << 20, Source: SourceSystem}})
	if p := currentProber(); p == nil || !p.IsRAMBackedDir("/tmp") {
		t.Fatal("expected registered prober")
	}
}
