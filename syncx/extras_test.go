package syncx

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBackoffModesAndResetIfHealthy(t *testing.T) {
	b := Backoff{Base: 10 * time.Millisecond, Max: 40 * time.Millisecond, JitterMode: JitterPlusHalf}
	d := b.Next()
	if d < 10*time.Millisecond || d >= 15*time.Millisecond {
		t.Fatalf("JitterPlusHalf delay = %v, want [10ms, 15ms)", d)
	}
	b.ResetIfHealthy(5*time.Millisecond, 10*time.Millisecond)
	if b.current != 20*time.Millisecond {
		t.Fatalf("should not reset when lived < window: current=%v", b.current)
	}
	b.ResetIfHealthy(15*time.Millisecond, 10*time.Millisecond)
	if b.current != 10*time.Millisecond {
		t.Fatalf("should reset when lived >= window: current=%v", b.current)
	}
}

func TestCoalescerBurstsAndSwapHint(t *testing.T) {
	var mu sync.Mutex
	var got []string
	c := NewCoalescer(CoalesceOptions{
		Quiet:    50 * time.Millisecond,
		MaxLag:   120 * time.Millisecond,
		SwapHint: 10 * time.Millisecond,
	}, func(key, reason string) {
		mu.Lock()
		got = append(got, key+":"+reason)
		mu.Unlock()
	})
	defer c.Stop()

	c.Push("cfg", "write", false)
	c.Push("cfg", "write", false)
	c.Push("cfg", "swap", true)
	time.Sleep(45 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != "cfg:write,swap" {
		t.Fatalf("got = %v, want [cfg:write,swap]", got)
	}
}

func TestGateContextCancellation(t *testing.T) {
	g := NewGate()
	if err := g.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := g.Acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire err = %v, want DeadlineExceeded", err)
	}
	g.Release()
}

func TestSingleflightIndependentCancelAndDedup(t *testing.T) {
	var sf Singleflight[string, int]
	var runs atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(2)

	var v2 int
	var shared2 bool
	var err1, err2 error

	go func() {
		defer wg.Done()
		ctx1, cancel1 := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel1()
		_, _, err1 = sf.Do(ctx1, "k", func(ctx context.Context) (int, error) {
			if runs.Add(1) == 1 {
				close(started)
			}
			select {
			case <-release:
				return 42, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		})
	}()

	<-started
	go func() {
		defer wg.Done()
		v2, shared2, err2 = sf.Do(context.Background(), "k", func(ctx context.Context) (int, error) {
			runs.Add(1)
			return 99, nil
		})
	}()
	time.Sleep(15 * time.Millisecond)
	time.Sleep(40 * time.Millisecond)
	close(release)
	wg.Wait()

	if !errors.Is(err1, context.DeadlineExceeded) {
		t.Fatalf("waiter1 err = %v, want DeadlineExceeded", err1)
	}
	if err2 != nil || v2 != 42 || !shared2 {
		t.Fatalf("waiter2 = (%d, %v, %v), want (42, true, nil)", v2, shared2, err2)
	}
	if runs.Load() != 1 {
		t.Fatalf("runs = %d, want 1", runs.Load())
	}
}

func TestTokenBucketAndCoarseClock(t *testing.T) {
	base := time.Unix(1000, 0)
	tb := NewTokenBucket(2, 2, base)
	if !tb.AllowAt(base) || !tb.AllowAt(base) || tb.AllowAt(base) {
		t.Fatal("initial burst mismatch")
	}
	if !tb.AllowAt(base.Add(500 * time.Millisecond)) {
		t.Fatal("expected refill after 500ms at 2 rps")
	}
	tb.Configure(10, 1, base.Add(time.Second))
	if !tb.AllowAt(base.Add(time.Second)) || tb.AllowAt(base.Add(time.Second)) {
		t.Fatal("post-configure burst mismatch")
	}
	if CoarseNowNano() <= 0 {
		t.Fatal("expected positive CoarseNowNano")
	}
}
