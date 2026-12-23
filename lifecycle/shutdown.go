package lifecycle

import (
	"context"
	"fmt"
	"sync"
)

// Shutdown owns one ordered cleanup sequence. Cancellation limits only the
// caller's wait, not the lifetime of borrowed handles; later callers await the
// same actual exit. Zero value is ready for use; do not copy after first Wait.
type Shutdown struct {
	once  sync.Once
	done  chan struct{}
	mu    sync.Mutex
	phase string
	err   error
}

// Wait starts cleanup exactly once and reports progress phase on caller timeout.
func (c *Shutdown) Wait(ctx context.Context, cleanup func(progress func(string)) error) error {
	c.once.Do(func() {
		c.done = make(chan struct{})
		c.phase = "starting cleanup"
		go func() {
			c.err = cleanup(func(p string) {
				c.mu.Lock()
				c.phase = p
				c.mu.Unlock()
			})
			close(c.done)
		}()
	})
	select {
	case <-c.done:
		return c.err
	default:
	}
	select {
	case <-c.done:
		return c.err
	case <-ctx.Done():
		c.mu.Lock()
		phase := c.phase
		c.mu.Unlock()
		return fmt.Errorf("lifecycle: shutdown incomplete (%s): %w", phase, ctx.Err())
	}
}
