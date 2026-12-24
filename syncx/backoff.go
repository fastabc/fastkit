package syncx

import (
	"context"
	"math"
	"math/rand/v2"
	"time"
)

// JitterMode selects the random multiplier range applied to Backoff delays.
type JitterMode uint8

const (
	// JitterHalf picks a delay in [0.5x, 1.0x) of the current step (default).
	JitterHalf JitterMode = iota
	// JitterPlusHalf picks a delay in [1.0x, 1.5x) of the current step.
	JitterPlusHalf
)

// Backoff computes jittered exponential delays to prevent synchronized
// reconnect or retry storms.
type Backoff struct {
	Base       time.Duration
	Max        time.Duration
	JitterMode JitterMode
	current    time.Duration
}

// Next returns the next jittered delay and advances the internal state.
func (b *Backoff) Next() time.Duration {
	base := b.Base
	if base <= 0 {
		base = time.Millisecond
	}
	limit := b.Max
	if limit < base {
		limit = base
	}
	if b.current <= 0 {
		b.current = base
	}
	if b.current > limit {
		b.current = limit
	}
	var delay time.Duration
	switch b.JitterMode {
	case JitterPlusHalf:
		half := b.current / 2
		span := max(int64(half), 1)
		// Saturate the positive jitter at the largest representable
		// duration rather than wrapping into an immediate negative wait.
		offset := time.Duration(rand.Int64N(span))
		delay = b.current + min(offset, time.Duration(math.MaxInt64)-b.current)
	default:
		half := b.current / 2
		span := max(int64(b.current-half), 1)
		delay = half + time.Duration(rand.Int64N(span))
	}
	next := b.current * 2
	if next <= 0 || next > limit {
		next = limit
	}
	b.current = next
	return delay
}

// Reset restores the backoff state to Base.
func (b *Backoff) Reset() {
	b.current = b.Base
}

// ResetIfHealthy resets the backoff step when the last attempt stayed healthy
// for at least healthyWindow.
func (b *Backoff) ResetIfHealthy(lived, healthyWindow time.Duration) {
	if healthyWindow > 0 && lived >= healthyWindow {
		b.Reset()
	}
}

// Wait sleeps for the next jittered delay or returns ctx.Err() if canceled.
func (b *Backoff) Wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(b.Next())
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}
