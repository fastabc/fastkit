package lifecycle

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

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

// CloseFn releases old state after DrainFn returns. Timeouts are cooperative.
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
// Configure Metrics and Logger before calling Swap/Publish.
//
// Publishing transfers ownership. Repeating the current pointer is allowed.
// Never republish an instance once replaced or uninstalled, even if it is
// still draining. Roll back by constructing a fresh instance. Drain and
// close hooks must not call Close on their own TwoPhase.
type TwoPhase[T any] struct {
	current atomic.Pointer[T]
	swapMu  sync.Mutex
	prepare PrepareFn[T]
	drain   DrainFn[T]
	close   CloseFn[T]

	// Register retirements under swapMu then pendingMu. Completion takes
	// only pendingMu so it never waits for a later prepare callback.
	pendingMu sync.Mutex
	pending   map[chan struct{}]struct{}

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
	start := time.Now()
	sink := t.Metrics
	var result string
	var err error
	func() {
		defer t.swapMu.Unlock()
		if t.prepare != nil {
			if err = t.prepare(ctx, next); err != nil {
				result = "prepare_failed"
				return
			}
		}
		result = t.publishLocked(next, drainTimeout)
	}()
	recordTwoPhaseResult(sink, result, time.Since(start), 0)
	return err
}

// Publish installs an already-prepared instance. It must be fresh or current.
func (t *TwoPhase[T]) Publish(next *T, drainTimeout time.Duration) {
	t.swapMu.Lock()
	start := time.Now()
	sink := t.Metrics
	result := t.publishLocked(next, drainTimeout)
	t.swapMu.Unlock()
	recordTwoPhaseResult(sink, result, time.Since(start), 0)
}

// Close uninstalls and synchronously drains the current value under ctx.
// It waits for retirements outstanding at that instant, including those of
// concurrent Close calls. A canceled wait can be retried. Later publications
// start a new generation and do not extend this wait. Hooks must observe ctx.
// Cancellation during the synchronous drain is reported after cleanup.
func (t *TwoPhase[T]) Close(ctx context.Context) error {
	t.swapMu.Lock()
	old := t.current.Swap(nil)
	sink, logger := t.Metrics, t.Logger
	t.pendingMu.Lock()
	waiting := make([]chan struct{}, 0, len(t.pending))
	for done := range t.pending {
		waiting = append(waiting, done)
	}
	var done chan struct{}
	if old != nil {
		done = t.beginLocked()
	}
	t.pendingMu.Unlock()
	t.swapMu.Unlock()
	if old != nil {
		func() {
			defer t.finish(done)
			t.drainOldContext(ctx, old, sink, logger)
		}()
	}
	for _, ch := range waiting {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return ctx.Err()
}

// One completion signal per outstanding retirement, shared by all waiters.
// No waiter goroutine or completed instance is retained after cancellation.
func (t *TwoPhase[T]) beginLocked() chan struct{} {
	if t.pending == nil {
		t.pending = make(map[chan struct{}]struct{})
	}
	done := make(chan struct{})
	t.pending[done] = struct{}{}
	return done
}

func (t *TwoPhase[T]) finish(done chan struct{}) {
	t.pendingMu.Lock()
	delete(t.pending, done)
	close(done)
	t.pendingMu.Unlock()
}

func (t *TwoPhase[T]) publishLocked(next *T, drainTimeout time.Duration) string {
	old := t.current.Swap(next)
	if old == nil {
		return "ok_initial"
	}
	if old != next {
		sink, logger := t.Metrics, t.Logger
		t.pendingMu.Lock()
		done := t.beginLocked()
		t.pendingMu.Unlock()
		go func() {
			defer t.finish(done)
			t.drainOld(old, drainTimeout, sink, logger)
		}()
	}
	return "ok"
}

func (t *TwoPhase[T]) drainOld(old *T, drainTimeout time.Duration, metricsSink Recorder, logger *slog.Logger) {
	if drainTimeout <= 0 {
		drainTimeout = 30 * time.Second
	}
	dctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	t.drainOldContext(dctx, old, metricsSink, logger)
}

func (t *TwoPhase[T]) drainOldContext(dctx context.Context, old *T, metricsSink Recorder, logger *slog.Logger) {
	start := time.Now()
	var drainErr error
	if t.drain != nil {
		drainErr = t.drain(dctx, old)
	}
	drainDur := time.Since(start)
	if drainErr != nil && logger != nil {
		logger.Warn("lifecycle: drain old resource", "error", drainErr, "elapsed", drainDur)
	}
	if t.close != nil {
		if err := t.close(old); err != nil && logger != nil {
			logger.Warn("lifecycle: close old resource", "error", err)
		}
	}

	switch {
	case drainErr != nil && dctx.Err() != nil:
		recordTwoPhaseResult(metricsSink, "drain_timeout", 0, drainDur)
	case drainErr != nil:
		recordTwoPhaseResult(metricsSink, "drain_error", 0, drainDur)
	default:
		recordTwoPhaseResult(metricsSink, "drained", 0, drainDur)
	}
}

func recordTwoPhaseResult(metricsSink Recorder, result string, swapDur, drainDur time.Duration) {
	if metricsSink != nil {
		metricsSink.Record(result, swapDur, drainDur)
	}
}
