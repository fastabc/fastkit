package syncx

import (
	"context"
	"errors"
	"sync"

	"github.com/fastabc/fastkit/errx"
)

// ErrGoexit means the shared function exited its goroutine without returning.
var ErrGoexit = errors.New("syncx: shared function exited without returning")

// Singleflight suppresses duplicate concurrent work per key while allowing
// each waiter to honor its own context cancellation independently. The shared
// execution context is canceled only when every active waiter has canceled.
type Singleflight[K comparable, V any] struct {
	mu    sync.Mutex
	calls map[K]*flightCall[V]
}

type flightCall[V any] struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	val     V
	err     error
}

// Do executes fn once for concurrent callers sharing key. shared reports
// whether the caller reused an in-flight call.
func (g *Singleflight[K, V]) Do(ctx context.Context, key K, fn func(context.Context) (V, error)) (val V, shared bool, err error) {
	if err := ctx.Err(); err != nil {
		var zero V
		return zero, false, err
	}
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[K]*flightCall[V])
	}
	if c, ok := g.calls[key]; ok {
		c.waiters++
		g.mu.Unlock()
		return g.await(ctx, key, c, true)
	}
	callCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c := &flightCall[V]{
		done:    make(chan struct{}),
		cancel:  cancel,
		waiters: 1,
	}
	g.calls[key] = c
	g.mu.Unlock()

	go func() {
		returned := false
		defer func() {
			if r := recover(); r != nil {
				c.err = errx.RecoverPanic(r)
			} else if !returned {
				c.err = ErrGoexit
			}
			g.mu.Lock()
			if g.calls[key] == c {
				delete(g.calls, key)
			}
			g.mu.Unlock()
			cancel()
			close(c.done)
		}()
		c.val, c.err = fn(callCtx)
		returned = true
	}()

	return g.await(ctx, key, c, false)
}

func (g *Singleflight[K, V]) await(ctx context.Context, key K, c *flightCall[V], shared bool) (V, bool, error) {
	select {
	case <-c.done:
		return c.val, shared, c.err
	case <-ctx.Done():
		g.mu.Lock()
		c.waiters--
		last := c.waiters == 0
		if last {
			if g.calls[key] == c {
				delete(g.calls, key)
			}
			c.cancel()
		}
		g.mu.Unlock()
		var zero V
		return zero, shared, ctx.Err()
	}
}
