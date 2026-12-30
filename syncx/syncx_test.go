package syncx

import (
	"context"
	"errors"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestBackoffBoundsAndReset(t *testing.T) {
	b := &Backoff{Base: 10 * time.Millisecond, Max: 40 * time.Millisecond}
	for range 10 {
		d := b.Next()
		if d < 5*time.Millisecond || d > 40*time.Millisecond {
			t.Fatalf("delay %v out of expected bounds", d)
		}
	}
	b.Reset()
	d := b.Next()
	if d < 5*time.Millisecond || d >= 10*time.Millisecond {
		t.Fatalf("after Reset, delay = %v, want [5ms, 10ms)", d)
	}
}

func TestBackoffWaitCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := &Backoff{Base: time.Second, Max: time.Second}
	if err := b.Wait(ctx); err != context.Canceled {
		t.Fatalf("Wait err = %v, want context.Canceled", err)
	}
}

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

func TestSingleflightRecoversPanic(t *testing.T) {
	var sf Singleflight[string, int]
	_, _, err := sf.Do(context.Background(), "panic-key", func(context.Context) (int, error) {
		panic("sensitive-panic-secret")
	})
	if err == nil {
		t.Fatal("expected error from panicking singleflight worker")
	}
	if strings.Contains(err.Error(), "sensitive-panic-secret") {
		t.Fatalf("panic payload leaked into error: %v", err)
	}
	// Subsequent call on same key succeeds after panic cleanup.
	v, _, err := sf.Do(context.Background(), "panic-key", func(context.Context) (int, error) {
		return 7, nil
	})
	if err != nil || v != 7 {
		t.Fatalf("post-panic Do = (%d, %v), want (7, nil)", v, err)
	}
}

func TestTokenBucketAndCoarseClock(t *testing.T) {
	base := time.Unix(1000, 0)
	tb := NewTokenBucket(2, 2, base)
	if !tb.AllowAt(base) {
		t.Fatal("initial burst mismatch (1st)")
	}
	if !tb.AllowAt(base) {
		t.Fatal("initial burst mismatch (2nd)")
	}
	if tb.AllowAt(base) {
		t.Fatal("initial burst mismatch (exceeded)")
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

func TestBackoffPlusHalfSaturatesDuration(t *testing.T) {
	const largest = time.Duration(math.MaxInt64)
	for range 16 {
		b := Backoff{Base: largest, Max: largest, JitterMode: JitterPlusHalf}
		if delay := b.Next(); delay != largest {
			t.Fatalf("overflowing positive jitter returned %v", delay)
		}
	}
}

func TestTokenBucketInvalidRateFailsClosedAndRecovers(t *testing.T) {
	now := time.Unix(0, 0)
	for _, rate := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -1} {
		for _, burst := range []int{0, 2} {
			b := NewTokenBucket(rate, burst, now)
			if b.AllowAt(now) || b.AllowAt(now.Add(time.Second)) {
				t.Fatal("invalid rate admitted a request")
			}
		}
		b := NewTokenBucket(2, 2, now)
		b.Configure(rate, 2, now)
		if b.AllowAt(now) || b.AllowAt(now.Add(time.Second)) {
			t.Fatal("invalid runtime rate admitted a request")
		}
		b.Configure(2, 2, now.Add(time.Second))
		if b.AllowAt(now.Add(time.Second)) || !b.AllowAt(now.Add(1500*time.Millisecond)) {
			t.Fatal("valid rate must refill from empty after invalid configuration")
		}
	}
	b := NewTokenBucket(0, 1, now)
	if !b.AllowAt(now) || b.AllowAt(now.Add(time.Hour)) {
		t.Fatal("valid zero-rate finite initial burst changed")
	}
}

func TestSingleflightGoexitSharedAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g Singleflight[string, int]
		started, finish := make(chan struct{}), make(chan struct{})
		exited := make(chan error, 2)
		go func() {
			_, _, err := g.Do(t.Context(), "one", func(context.Context) (int, error) {
				close(started)
				<-finish
				runtime.Goexit()
				return 0, nil
			})
			exited <- err
		}()
		<-started
		go func() {
			_, shared, err := g.Do(t.Context(), "one", func(context.Context) (int, error) { return 0, errors.New("unexpected new leader") })
			if !shared {
				t.Error("lost shared call")
			}
			exited <- err
		}()
		synctest.Wait()
		close(finish)
		for range 2 {
			if err := <-exited; !errors.Is(err, ErrGoexit) {
				t.Fatalf("Goexit result = %v", err)
			}
		}
		value, shared, err := g.Do(t.Context(), "one", func(context.Context) (int, error) { return 0, nil })
		if err != nil || value != 0 || shared {
			t.Fatalf("retry = (%d, %t, %v)", value, shared, err)
		}
	})
}

func TestCoalesceRetainsUniqueReasonsOnIngress(t *testing.T) {
	var b burst
	for range 100_000 {
		b.addReason("alpha")
	}
	if len(b.reasons) != 1 || b.seen != nil {
		t.Fatalf("duplicate storage: reasons=%d seen=%d", len(b.reasons), len(b.seen))
	}
	for _, r := range []string{"beta", "alpha", "", "beta", "gamma", ""} {
		b.addReason(r)
	}
	if got := strings.Join(b.reasons, ","); got != "alpha,beta,,gamma" {
		t.Fatalf("first-seen order = %q", got)
	}
}
