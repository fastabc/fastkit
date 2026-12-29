package lifecycle

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestShutdownRunsOnceAndTracksPhase(t *testing.T) {
	var s Shutdown
	var runs atomic.Int32
	gate := make(chan struct{})

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	err := s.Wait(ctx, func(progress func(string)) error {
		runs.Add(1)
		progress("draining connections")
		<-gate
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "draining connections") {
		t.Fatalf("expected timeout with phase, got: %v", err)
	}
	close(gate)
	if err := s.Wait(context.Background(), func(func(string)) error {
		runs.Add(1)
		return errors.New("must not run")
	}); err != nil {
		t.Fatalf("second Wait err = %v", err)
	}
	if runs.Load() != 1 {
		t.Fatalf("cleanup ran %d times, want 1", runs.Load())
	}
}

func TestTwoPhaseSwapAndRollback(t *testing.T) {
	var drained, closed atomic.Int32
	tp := NewTwoPhase(
		func(_ context.Context, next *int) error {
			if *next < 0 {
				return errors.New("bad next")
			}
			return nil
		},
		func(_ context.Context, _ *int) error {
			drained.Add(1)
			return nil
		},
		func(_ *int) error {
			closed.Add(1)
			return nil
		},
	)
	v1, v2, bad := 1, 2, -1
	if err := tp.Swap(context.Background(), &v1, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := tp.Swap(context.Background(), &bad, time.Second); err == nil {
		t.Fatal("expected prepare error")
	}
	if *tp.Current() != 1 {
		t.Fatalf("current = %d, want 1", *tp.Current())
	}
	if err := tp.Swap(context.Background(), &v2, time.Second); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for (drained.Load() == 0 || closed.Load() == 0) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if drained.Load() != 1 || closed.Load() != 1 || *tp.Current() != 2 {
		t.Fatalf("drained=%d closed=%d current=%d", drained.Load(), closed.Load(), *tp.Current())
	}
}

func TestRunPeriodicWakeAndPanicSafe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wake := make(chan struct{}, 1)
	var runs atomic.Int32
	var errs atomic.Int32
	done := make(chan struct{})

	go func() {
		defer close(done)
		RunPeriodic(ctx, PeriodicOptions{
			Every: time.Hour,
			Wake:  wake,
			OnError: func(err error) {
				if strings.Contains(err.Error(), "secret-panic") {
					t.Errorf("panic value leaked: %v", err)
				}
				errs.Add(1)
			},
		}, func(context.Context) error {
			if runs.Add(1) == 1 {
				panic("secret-panic")
			}
			cancel()
			return nil
		})
	}()

	wake <- struct{}{}
	time.Sleep(20 * time.Millisecond)
	wake <- struct{}{}
	<-done
	if runs.Load() != 2 || errs.Load() != 1 {
		t.Fatalf("runs=%d errs=%d, want 2/1", runs.Load(), errs.Load())
	}
}

func TestSignalContextCancel(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, stop := SignalContext(parent)
	defer stop()
	cancelParent()
	<-ctx.Done()
}

func TestClosedWakePreservesSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		wake := make(chan struct{}, 1)
		wake <- struct{}{}
		close(wake)
		start := time.Now()
		calls := 0
		RunPeriodic(ctx, PeriodicOptions{Every: time.Hour, Wake: wake}, func(context.Context) error {
			calls++
			if calls == 2 {
				cancel()
			}
			return nil
		})
		if calls != 2 || time.Since(start) != time.Hour {
			t.Fatalf("ran %d times in %s", calls, time.Since(start))
		}
	})
}

func TestTwoPhaseRepublish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var drained, closed atomic.Int32
		p := NewTwoPhase[int](nil, func(context.Context, *int) error {
			drained.Add(1)
			return nil
		}, func(*int) error {
			closed.Add(1)
			return nil
		})
		a, b := 1, 2
		p.Publish(&a, time.Second)
		p.Publish(&a, time.Second)
		if err := p.Swap(context.Background(), &a, time.Second); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if closed.Load() != 0 || drained.Load() != 0 {
			t.Fatal("retired current resource")
		}
		p.Publish(&b, time.Second)
		synctest.Wait()
		if closed.Load() != 1 || drained.Load() != 1 {
			t.Fatal("expected one retirement")
		}
	})
}

func TestRunPeriodicCanceledContextDoesNotConsumeWake(t *testing.T) {
	for range 32 {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		wake := make(chan struct{}, 1)
		wake <- struct{}{}
		RunPeriodic(ctx, PeriodicOptions{Every: time.Hour, Wake: wake}, func(context.Context) error {
			t.Fatal("a canceled periodic runner invoked work")
			return nil
		})
		if len(wake) != 1 {
			t.Fatal("already canceled runner consumed a pending wake")
		}
	}
}

func TestTwoPhaseCloseDrainsActiveAndPending(t *testing.T) {
	gate := make(chan struct{})
	var drained, closed atomic.Int32
	tp := NewTwoPhase[int](nil,
		func(ctx context.Context, v *int) error {
			if *v == 1 {
				select {
				case <-gate:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			drained.Add(1)
			return nil
		},
		func(*int) error {
			closed.Add(1)
			return nil
		},
	)
	v1, v2 := 1, 2
	tp.Publish(&v1, time.Second)
	tp.Publish(&v2, time.Second) // starts background drain for v1 blocked on gate

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- tp.Close(context.Background())
	}()
	time.Sleep(15 * time.Millisecond)
	close(gate)
	if err := <-closeDone; err != nil {
		t.Fatalf("Close: %v", err)
	}
	if tp.Current() != nil {
		t.Fatal("Current non-nil after Close")
	}
	if drained.Load() != 2 || closed.Load() != 2 {
		t.Fatalf("drained=%d closed=%d, want 2/2", drained.Load(), closed.Load())
	}
}

func TestTwoPhaseCloseActiveCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{})
	closed := make(chan struct{})
	tp := NewTwoPhase[int](nil, func(ctx context.Context, _ *int) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}, func(*int) error {
		close(closed)
		return nil
	})
	tp.Publish(new(int), time.Second)
	done := make(chan error, 1)
	go func() { done <- tp.Close(ctx) }()
	<-entered
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Close after active drain canceled: got %v, want context.Canceled", err)
	}
	select {
	case <-closed:
	default:
		t.Fatal("active instance was not closed before Close returned")
	}
	if err := tp.Close(t.Context()); err != nil {
		t.Fatalf("retry after cancellation: %v", err)
	}
}

func TestTwoPhaseCloseGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b, rollback := 1, 2, 1
		entered, release := make(chan struct{}), make(chan struct{})
		closed := make(chan *int, 3)
		tp := NewTwoPhase[int](nil, func(_ context.Context, v *int) error {
			if v == &a {
				close(entered)
				<-release
			}
			return nil
		}, func(v *int) error { closed <- v; return nil })
		tp.Publish(&a, time.Second)
		done := make(chan error, 2)
		go func() { done <- tp.Close(t.Context()) }()
		<-entered
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if err := tp.Close(canceled); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		go func() { done <- tp.Close(t.Context()) }()
		synctest.Wait()
		if len(done) != 0 {
			t.Fatal("concurrent Close ignored drain")
		}
		tp.Publish(&b, time.Second)
		tp.Publish(&rollback, time.Second)
		synctest.Wait()
		if len(closed) != 1 || <-closed != &b {
			t.Fatal("unexpected retirement")
		}
		close(release)
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if <-closed != &a || tp.Current() != &rollback {
			t.Fatal("retired rollback instance")
		}
		if err := tp.Close(t.Context()); err != nil || <-closed != &rollback {
			t.Fatal(err)
		}
	})
}

func TestTwoPhaseCloseDoesNotWaitForLaterPrepare(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"normal", nil},
		{"canceled", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active, next := 1, 2
			draining := make(chan struct{})
			preparing := make(chan struct{})
			closeReturned := make(chan struct{})
			closeCtx, cancelClose := context.WithCancel(t.Context())
			defer cancelClose()
			tp := NewTwoPhase[int](func(ctx context.Context, _ *int) error {
				// The new instance needs the previous Close to finish first.
				close(preparing)
				select {
				case <-closeReturned:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}, func(ctx context.Context, old *int) error {
				if old == &active {
					close(draining)
					<-preparing
					if tc.want == context.Canceled {
						cancelClose()
					}
				}
				return ctx.Err()
			}, nil)
			tp.Publish(&active, time.Second)

			swapped := make(chan error, 1)
			go func() {
				<-draining
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				swapped <- tp.Swap(ctx, &next, time.Second)
			}()
			err := tp.Close(closeCtx)
			close(closeReturned)
			if !errors.Is(err, tc.want) {
				t.Errorf("Close = %v, want %v", err, tc.want)
			}
			if err := <-swapped; err != nil {
				t.Fatalf("later prepare timed out waiting for Close: %v", err)
			}
			if tp.Current() != &next {
				t.Fatal("later instance was not published")
			}
			if err := tp.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
