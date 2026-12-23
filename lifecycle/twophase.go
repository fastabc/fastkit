package lifecycle

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// Lifecycle is the minimum surface every connection-stateful resource exposes.
type Lifecycle interface {
	Drain(ctx context.Context) error
	Close() error
}

// Drainable extends Lifecycle with a closed-when-drained channel.
type Drainable interface {
	Lifecycle
	Drained() <-chan struct{}
}

// PreparedChange is fallible work staged before an atomic publication.
type PreparedChange interface {
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

// PreparedChangeFunc adapts commit and rollback functions to PreparedChange.
type PreparedChangeFunc struct {
	CommitFunc   func(context.Context) error
	RollbackFunc func(context.Context) error
}

func (f PreparedChangeFunc) Commit(ctx context.Context) error {
	if f.CommitFunc == nil {
		return nil
	}
	return f.CommitFunc(ctx)
}

func (f PreparedChangeFunc) Rollback(ctx context.Context) error {
	if f.RollbackFunc == nil {
		return nil
	}
	return f.RollbackFunc(ctx)
}

// PrepareFn runs before an atomic swap commits.
type PrepareFn[T any] func(ctx context.Context, next *T) error

// DrainFn runs asynchronously after an atomic swap commits.
type DrainFn[T any] func(ctx context.Context, old *T) error

// CloseFn releases old state after DrainFn completes or times out.
type CloseFn[T any] func(old *T) error

// Recorder receives swap and drain lifecycle metrics.
type Recorder interface {
	Record(result string, swapDur, drainDur time.Duration)
}

// NopRecorder is a no-op lifecycle metrics sink.
type NopRecorder struct{}

func (NopRecorder) Record(string, time.Duration, time.Duration) {}

// TwoPhase swaps state atomically after prepare succeeds, then drains the old
// state asynchronously. Logger is optional (nil keeps TwoPhase silent).
type TwoPhase[T any] struct {
	current atomic.Pointer[T]
	swapMu  sync.Mutex
	prepare PrepareFn[T]
	drain   DrainFn[T]
	close   CloseFn[T]

	Metrics Recorder
	Logger  *slog.Logger
}

// NewTwoPhase wires prepare, drain, and close hooks. Nil hooks are no-ops.
func NewTwoPhase[T any](prepare PrepareFn[T], drain DrainFn[T], close CloseFn[T]) *TwoPhase[T] {
	return &TwoPhase[T]{prepare: prepare, drain: drain, close: close}
}

// Current returns the currently installed value.
func (t *TwoPhase[T]) Current() *T { return t.current.Load() }

// Swap installs next after prepare succeeds and drains old asynchronously.
func (t *TwoPhase[T]) Swap(ctx context.Context, next *T, drainTimeout time.Duration) error {
	t.swapMu.Lock()
	defer t.swapMu.Unlock()

	start := time.Now()
	if t.prepare != nil {
		if err := t.prepare(ctx, next); err != nil {
			t.recordResult("prepare_failed", time.Since(start), 0)
			return err
		}
	}
	t.publishLocked(next, drainTimeout, start)
	return nil
}

// Publish installs an already-prepared value atomically and drains old asynchronously.
func (t *TwoPhase[T]) Publish(next *T, drainTimeout time.Duration) {
	t.swapMu.Lock()
	defer t.swapMu.Unlock()
	t.publishLocked(next, drainTimeout, time.Now())
}

func (t *TwoPhase[T]) publishLocked(next *T, drainTimeout time.Duration, start time.Time) {
	old := t.current.Swap(next)
	if old == nil {
		t.recordResult("ok_initial", time.Since(start), 0)
		return
	}
	if old != next {
		go t.drainOld(old, drainTimeout)
	}
	t.recordResult("ok", time.Since(start), 0)
}

func (t *TwoPhase[T]) drainOld(old *T, drainTimeout time.Duration) {
	if drainTimeout <= 0 {
		drainTimeout = 30 * time.Second
	}
	dctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()

	start := time.Now()
	var drainErr error
	if t.drain != nil {
		drainErr = t.drain(dctx, old)
	}
	drainDur := time.Since(start)
	if drainErr != nil && t.Logger != nil {
		t.Logger.Warn("lifecycle: drain old resource", "error", drainErr, "elapsed", drainDur)
	}
	if t.close != nil {
		if err := t.close(old); err != nil && t.Logger != nil {
			t.Logger.Warn("lifecycle: close old resource", "error", err)
		}
	}

	switch {
	case drainErr != nil && dctx.Err() != nil:
		t.recordResult("drain_timeout", 0, drainDur)
	case drainErr != nil:
		t.recordResult("drain_error", 0, drainDur)
	default:
		t.recordResult("drained", 0, drainDur)
	}
}

func (t *TwoPhase[T]) recordResult(result string, swapDur, drainDur time.Duration) {
	if t.Metrics != nil {
		t.Metrics.Record(result, swapDur, drainDur)
	}
}
