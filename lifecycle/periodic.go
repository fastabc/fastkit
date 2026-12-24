package lifecycle

import (
	"context"
	"math/rand/v2"
	"time"

	"github.com/fastabc/fastkit/errx"
)

// PeriodicOptions configures RunPeriodic.
type PeriodicOptions struct {
	Every   time.Duration // required positive interval between runs
	Timeout time.Duration // optional per-run context timeout
	Jitter  float64       // fraction in [0, 0.5] subtracted randomly from each wait
	Wake    <-chan struct{}
	OnError func(error)
}

// RunPeriodic executes run repeatedly until ctx is canceled. Panics inside run
// are recovered via errx.RecoverPanic (omitting potentially sensitive panic
// values) and forwarded to OnError.
func RunPeriodic(ctx context.Context, opts PeriodicOptions, run func(context.Context) error) {
	if opts.Every <= 0 || run == nil || ctx.Err() != nil {
		return
	}
	jitter := opts.Jitter
	if jitter < 0 {
		jitter = 0
	} else if jitter > 0.5 {
		jitter = 0.5
	}

	nextDelay := func() time.Duration {
		if jitter == 0 {
			return opts.Every
		}
		maxDrop := int64(float64(opts.Every) * jitter)
		if maxDrop <= 0 {
			return opts.Every
		}
		return opts.Every - time.Duration(rand.Int64N(maxDrop))
	}

	invoke := func() {
		rctx := ctx
		var cancel context.CancelFunc
		if opts.Timeout > 0 {
			rctx, cancel = context.WithTimeout(ctx, opts.Timeout)
			defer cancel()
		}
		defer func() {
			if r := recover(); r != nil && opts.OnError != nil {
				opts.OnError(errx.RecoverPanic(r))
			}
		}()
		if err := run(rctx); err != nil && opts.OnError != nil {
			opts.OnError(err)
		}
	}

	timer := time.NewTimer(nextDelay())
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-opts.Wake:
			if !ok {
				opts.Wake = nil
				continue
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			if ctx.Err() != nil {
				return
			}
			invoke()
			timer.Reset(nextDelay())
		case <-timer.C:
			if ctx.Err() != nil {
				return
			}
			invoke()
			timer.Reset(nextDelay())
		}
	}
}
