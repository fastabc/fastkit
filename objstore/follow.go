package objstore

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/fastabc/fastkit/syncx"
)

const (
	defaultFollowBackoffBase   = 20 * time.Millisecond
	defaultFollowBackoffMax    = 5 * time.Second
	defaultFollowHealthyWindow = 2 * time.Second
)

var (
	errStaleFollowView  = errors.New("objstore: lagging view revision behind high-water mark")
	errWatchStreamEnded = errors.New("objstore: watch stream closed")
	errNonMonotonicRev  = errors.New("objstore: non-monotonic watch revision")
)

// FollowOptions configures Follow's baseline snapshot, incremental batch
// handler, disconnect hook, and reconnect backoff.
type FollowOptions struct {
	// Ranges selects the watched key ranges. An empty slice watches all objects
	// (normalized to []Range{{}} so View snapshots every matching object).
	Ranges []Range
	// BackoffBase sets the initial reconnect backoff (default 20ms).
	BackoffBase time.Duration
	// BackoffMax sets the maximum reconnect backoff (default 5s).
	BackoffMax time.Duration
	// HealthyWindow sets how long a stream must stay healthy before backoff
	// resets on disconnect (default 2s).
	HealthyWindow time.Duration
	// OnReset is invoked on every coherent baseline View snapshot (required).
	OnReset func(ctx context.Context, view View) error
	// OnBatch is invoked for every strictly newer committed RevisionBatch (required).
	OnBatch func(ctx context.Context, batch RevisionBatch) error
	// OnDisconnect is optionally invoked whenever a session fails or closes
	// while ctx is still active, before sleeping to reconnect.
	OnDisconnect func(err error)
}

// Follow streams a strictly monotonic, gap-free projection for opts.Ranges
// until ctx is canceled. When st supports ResumeWatcher, it snapshots View
// first and opens WatchFrom(view.Revision); otherwise it opens Watch before
// View so mutations between baseline and subscription are never lost.
func Follow(ctx context.Context, st Store, opts FollowOptions) error {
	if err := ValidateWatchRanges(opts.Ranges); err != nil {
		return err
	}
	if st == nil {
		return errors.New("objstore: follow requires non-nil store")
	}
	if opts.OnReset == nil || opts.OnBatch == nil {
		return errors.New("objstore: follow requires OnReset and OnBatch callbacks")
	}
	base := opts.BackoffBase
	if base <= 0 {
		base = defaultFollowBackoffBase
	}
	maxDelay := opts.BackoffMax
	if maxDelay < base {
		maxDelay = max(defaultFollowBackoffMax, base)
	}
	healthyWin := opts.HealthyWindow
	if healthyWin <= 0 {
		healthyWin = defaultFollowHealthyWindow
	}

	ranges := slices.Clone(opts.Ranges)
	if len(ranges) == 0 {
		ranges = []Range{{}}
	}
	canResume := SupportsResumeWatch(st)
	backoff := syncx.Backoff{Base: base, Max: maxDelay}
	var highWater int64
	firstAttempt := true

	for ctx.Err() == nil {
		if !firstAttempt {
			if err := backoff.Wait(ctx); err != nil {
				return err
			}
		}
		firstAttempt = false

		attemptCtx, cancel := context.WithCancel(ctx)
		stream, view, err := openFollowSession(attemptCtx, st, canResume, highWater, ranges)
		if err != nil {
			cancel()
			if opts.OnDisconnect != nil && ctx.Err() == nil {
				opts.OnDisconnect(err)
			}
			continue
		}
		if err := opts.OnReset(attemptCtx, view); err != nil {
			cancel()
			if opts.OnDisconnect != nil && ctx.Err() == nil {
				opts.OnDisconnect(err)
			}
			continue
		}

		connectedAt := time.Now()
		rev := view.Revision
		highWater = rev
		var streamErr error
		for attemptCtx.Err() == nil {
			select {
			case <-attemptCtx.Done():
				streamErr = attemptCtx.Err()
			case batch, ok := <-stream:
				if !ok {
					streamErr = errWatchStreamEnded
					break
				}
				if batch.Revision <= view.Revision {
					// Already included in baseline View snapshot (normal when Watch
					// was opened before View on non-resumable stores).
					continue
				}
				if batch.Revision < rev || (batch.Revision == rev && len(batch.Events) > 0) {
					streamErr = errNonMonotonicRev
					break
				}
				if batch.Revision == rev {
					continue
				}
				backoff.Reset()
				if err := opts.OnBatch(attemptCtx, batch); err != nil {
					streamErr = err
					break
				}
				rev = batch.Revision
				highWater = rev
			}
			if streamErr != nil {
				break
			}
		}
		cancel()
		backoff.ResetIfHealthy(time.Since(connectedAt), healthyWin)
		if opts.OnDisconnect != nil && ctx.Err() == nil {
			opts.OnDisconnect(streamErr)
		}
	}
	return ctx.Err()
}

func openFollowSession(
	ctx context.Context,
	st Store,
	canResume bool,
	highWater int64,
	ranges []Range,
) (<-chan RevisionBatch, View, error) {
	if canResume {
		view, err := st.View(ctx, ranges)
		if err != nil {
			return nil, View{}, err
		}
		if view.Revision < highWater {
			return nil, View{}, errStaleFollowView
		}
		stream, err := WatchFrom(ctx, st, view.Revision, ranges...)
		if err != nil {
			return nil, View{}, err
		}
		return stream, view, nil
	}
	stream, err := st.Watch(ctx, ranges...)
	if err != nil {
		return nil, View{}, err
	}
	view, err := st.View(ctx, ranges)
	if err != nil {
		return nil, View{}, err
	}
	if view.Revision < highWater {
		return nil, View{}, errStaleFollowView
	}
	return stream, view, nil
}
