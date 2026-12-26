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
// Configure Metrics and Logger before calling Swap/Publish.
type TwoPhase[T any] struct {
	current atomic.Pointer[T]
	swapMu  sync.Mutex
	wg      sync.WaitGroup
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
	metricsSink := t.Metrics
	if t.prepare != nil {
		if err := t.prepare(ctx, next); err != nil {
			recordTwoPhaseResult(metricsSink, "prepare_failed", time.Since(start), 0)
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

// Close uninstalls the currently active value, drains and closes it under ctx,
// and waits for any previously retired background drains to finish or until ctx
// is canceled.
func (t *TwoPhase[T]) Close(ctx context.Context) error {
	t.swapMu.Lock()
	old := t.current.Swap(nil)
	metricsSink, logger := t.Metrics, t.Logger
	t.swapMu.Unlock()

	if old != nil {
		t.drainOldContext(ctx, old, metricsSink, logger)
	}
	done := make(chan struct{})
	go func() {
		t.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *TwoPhase[T]) publishLocked(next *T, drainTimeout time.Duration, start time.Time) {
	metricsSink, logger := t.Metrics, t.Logger
	old := t.current.Swap(next)
	if old == nil {
		recordTwoPhaseResult(metricsSink, "ok_initial", time.Since(start), 0)
		return
	}
	if old != next {
		t.wg.Add(1)
		go func() {
			defer t.wg.Done()
			t.drainOld(old, drainTimeout, metricsSink, logger)
		}()
	}
	recordTwoPhaseResult(metricsSink, "ok", time.Since(start), 0)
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
