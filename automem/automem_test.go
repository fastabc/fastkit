package automem

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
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
	// The parent counter is missing. Fall back to the known leaf usage.
	if q.Source != SourceCgroupV2 || q.LimitBytes != 536870912 || q.UsageBytes != 134217728 || q.AvailBytes != 402653184 {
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
		ReadOSUsed: func() uint64 { return 0 },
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

func (f fakeProber) DetectPlatformQuota() Quota                                  { return f.q }
func (f fakeProber) IsRAMBackedDir(string) bool                                  { return true }
func (f fakeProber) NewHostAvailReader(Quota) func() (uint64, bool)              { return nil }
func (f fakeProber) NewOSUsageReader(Quota) func() (workingSet, totalRSS uint64) { return nil }

func TestRegisterPlatformProber(t *testing.T) {
	defer RegisterPlatformProber(nil)
	RegisterPlatformProber(fakeProber{q: Quota{LimitBytes: 128 << 20, Source: SourceSystem}})
	if p := currentProber(); p == nil || !p.IsRAMBackedDir("/tmp") {
		t.Fatal("expected registered prober")
	}
}

func TestMonitorOSUsageAndWaitingSemaphore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		used := uint64(10)
		m := NewMonitor(MonitorConfig{
			LimitBytes: 100,
			ReadRtUsed: func() uint64 { return 10 },
			ReadOSUsed: func() uint64 { return used },
			FreeOS:     func() {},
		})
		s := NewSemaphore(1, m)
		if err := s.TryAcquire(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		done := make(chan error, 2)
		for range 2 {
			go func() { done <- s.Acquire(ctx) }()
		}
		synctest.Wait()
		used = 90
		if m.CheckOnce() != StateDanger {
			t.Fatal("OS usage should trigger danger")
		}
		for range 2 {
			if err := <-done; !errors.Is(err, ErrMemoryDanger) {
				t.Errorf("got %v, want danger", err)
			}
		}
		if s.InFlight() != 1 {
			t.Fatal("lost held slot")
		}
		s.Release()
		used = 10
		if m.CheckOnce() != StateNormal {
			t.Fatal("did not recover")
		}
		if err := s.Acquire(context.Background()); err != nil {
			t.Fatal(err)
		}
		s.Release()
	})
}

func TestSemaphoreCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := NewSemaphore(1, nil)
	for range 100 {
		if err := s.Acquire(ctx); !errors.Is(err, context.Canceled) || s.InFlight() != 0 {
			t.Fatalf("canceled acquire returned %v, held %d", err, s.InFlight())
		}
	}
}

func TestSemaphoreCanceledWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewSemaphore(1, nil)
		if err := s.TryAcquire(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- s.Acquire(ctx) }()
		synctest.Wait()
		cancel()
		s.Release()
		if err := <-done; !errors.Is(err, context.Canceled) || s.InFlight() != 0 {
			t.Fatalf("queued cancellation returned %v, held %d", err, s.InFlight())
		}
	})
}

func TestSharedCgroupHeadroomAndPressure(t *testing.T) {
	for _, v := range []struct {
		source                     QuotaSource
		cgroup, base, limit, usage string
	}{
		{SourceCgroupV2, "0::/pod/app", "", "memory.max", "memory.current"},
		{SourceCgroupV1, "5:memory:/pod/app", "memory", "memory.limit_in_bytes", "memory.usage_in_bytes"},
	} {
		t.Run(string(v.source), func(t *testing.T) {
			root := t.TempDir()
			proc, cg := filepath.Join(root, "proc"), filepath.Join(root, "cg")
			pod := filepath.Join(cg, v.base, "pod")
			app := filepath.Join(pod, "app")
			write := func(dir, file, value string) {
				t.Helper()
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, file), []byte(value+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write(filepath.Join(proc, "self"), "cgroup", v.cgroup)
			write(pod, v.limit, "100000000")
			write(pod, v.usage, "95000000")
			write(app, v.limit, "50000000")
			write(app, v.usage, "10000000")
			q := DetectQuotaFromRoots(proc, cg)
			if q.Source != v.source || q.LimitBytes != 50_000_000 || q.AvailBytes != 5_000_000 || q.UsageBytes != 10_000_000 {
				t.Fatalf("wrong hierarchical quota: %+v", q)
			}
			m := NewMonitor(MonitorConfig{Quota: q, ReadRtUsed: func() uint64 { return 0 }, FreeOS: func() {}})
			if m.CheckOnce() != StateDanger || m.Snapshot().UsagePct != 95 {
				t.Fatalf("missing shared pressure: %+v", m.Snapshot())
			}
			write(pod, v.usage, "20000000")
			if m.CheckOnce() != StateNormal || m.Snapshot().UsagePct != 20 {
				t.Fatalf("missing recovery: %+v", m.Snapshot())
			}
			if q := DetectQuotaFromRoots(proc, cg); q.AvailBytes != 40_000_000 {
				t.Fatalf("expected child headroom, got %+v", q)
			}
			write(app, v.usage, "45000000")
			write(pod, v.usage, "60000000")
			if m.CheckOnce() != StateDanger || m.Snapshot().UsagePct != 90 {
				t.Fatalf("missing leaf pressure: %+v", m.Snapshot())
			}
		})
	}
}

func TestExplicitExtensionQuota(t *testing.T) {
	t.Setenv("AUTOMEMLIMIT", "")
	t.Setenv("GOMEMLIMIT", "")
	result := AutoTune(
		WithApplyRuntime(false),
		WithEnvPrefix(""),
		WithProvider(func() Quota {
			return Quota{Source: SourceJetsam, LimitBytes: 50 << 20}
		}),
	)
	if result.LimitBytes != ComputeSoftLimit(50<<20, DefaultContainerRatio, 0) {
		t.Fatalf("explicit extension quota: %+v", result)
	}
}

func BenchmarkReadProcSelfPrivateRSS(b *testing.B) {
	path := filepath.Join(b.TempDir(), "statm")
	if err := os.WriteFile(path, []byte("8192 4096 1024\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		private, rss, ok := ReadProcSelfPrivateRSSZeroAlloc(path, 4096)
		if !ok || private != 3072*4096 || rss != 4096*4096 {
			b.Fatalf("unexpected sample: private=%d rss=%d ok=%t", private, rss, ok)
		}
	}
}
