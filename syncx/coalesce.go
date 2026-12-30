package syncx

import (
	"strings"
	"sync"
	"time"
)

// Default coalescing timing parameters.
const (
	DefaultQuiet    = 30 * time.Millisecond
	DefaultMaxLag   = 250 * time.Millisecond
	DefaultSwapHint = 5 * time.Millisecond
)

// CoalesceOptions configures a Coalescer. Zero values fall back to Default*.
type CoalesceOptions struct {
	Quiet    time.Duration
	MaxLag   time.Duration
	SwapHint time.Duration
}

func (o CoalesceOptions) normalize() CoalesceOptions {
	if o.Quiet <= 0 {
		o.Quiet = DefaultQuiet
	}
	if o.MaxLag <= 0 {
		o.MaxLag = DefaultMaxLag
	}
	if o.SwapHint <= 0 {
		o.SwapHint = DefaultSwapHint
	}
	if o.SwapHint > o.Quiet {
		o.SwapHint = o.Quiet
	}
	return o
}

// Coalescer combines event bursts independently per key, bounded by MaxLag.
// Swap commits shorten the window to SwapHint for atomic symlink swaps.
type Coalescer struct {
	opts CoalesceOptions
	fn   func(key, reason string)

	mu        sync.Mutex
	bursts    map[string]*burst
	stopped   bool
	callbacks sync.WaitGroup
}

type burst struct {
	timer    *time.Timer
	deadline time.Time
	fireAt   time.Time
	reasons  []string
	seen     map[string]struct{}
	swapSeen bool
}

// NewCoalescer creates a coalescer; fn runs in background goroutines.
func NewCoalescer(opts CoalesceOptions, fn func(key, reason string)) *Coalescer {
	return &Coalescer{
		opts:   opts.normalize(),
		fn:     fn,
		bursts: map[string]*burst{},
	}
}

// Push records an event and rearms its key's window. swapCommit shortens it to
// SwapHint; later non-swap events cannot extend it.
func (c *Coalescer) Push(key, reason string, swapCommit bool) {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	now := time.Now()
	var evictedReasons []string
	var fireEvicted bool

	b, ok := c.bursts[key]
	if ok && !now.Before(b.deadline) {
		if b.timer != nil {
			b.timer.Stop()
		}
		evictedReasons = b.reasons
		fireEvicted = len(evictedReasons) > 0
		delete(c.bursts, key)
		ok = false
	}
	if !ok {
		b = &burst{deadline: now.Add(c.opts.MaxLag)}
		c.bursts[key] = b
	}
	b.addReason(reason)
	if !b.swapSeen || swapCommit {
		window := c.opts.Quiet
		if swapCommit {
			b.swapSeen = true
			window = c.opts.SwapHint
		}
		b.fireAt = now.Add(min(window, b.deadline.Sub(now)))
		delay := max(time.Until(b.fireAt), 0)
		if b.timer == nil {
			b.timer = time.AfterFunc(delay, func() { c.flush(key, b) })
		} else {
			b.timer.Reset(delay)
		}
	}
	if fireEvicted {
		c.callbacks.Go(func() { c.fn(key, strings.Join(evictedReasons, ",")) })
	}
	c.mu.Unlock()
}

func (c *Coalescer) flush(key string, self *burst) {
	c.mu.Lock()
	b, ok := c.bursts[key]
	if !ok || b != self || c.stopped {
		c.mu.Unlock()
		return
	}
	if rem := time.Until(b.fireAt); rem > 0 {
		b.timer.Reset(rem)
		c.mu.Unlock()
		return
	}
	delete(c.bursts, key)
	reasons := b.reasons
	c.callbacks.Add(1)
	c.mu.Unlock()
	defer c.callbacks.Done()

	if len(reasons) == 0 {
		return
	}
	c.fn(key, strings.Join(reasons, ","))
}

// Stop disarms pending bursts and waits for dispatched callbacks to complete.
func (c *Coalescer) Stop() {
	c.mu.Lock()
	c.stopped = true
	for k, b := range c.bursts {
		if b.timer != nil {
			b.timer.Stop()
		}
		delete(c.bursts, k)
	}
	c.mu.Unlock()
	c.callbacks.Wait()
}

// addReason keeps the first-seen order. Single-reason bursts never need a map.
func (b *burst) addReason(reason string) {
	if len(b.reasons) == 0 {
		b.reasons = append(b.reasons, reason)
		return
	}
	if b.reasons[0] == reason {
		return
	}
	if b.seen == nil {
		b.seen = make(map[string]struct{})
	} else if _, exists := b.seen[reason]; exists {
		return
	}
	b.seen[reason] = struct{}{}
	b.reasons = append(b.reasons, reason)
}
