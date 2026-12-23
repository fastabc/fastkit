package syncx

import "context"

// Gate serializes concurrent operations while honoring caller context cancellation.
// Create with NewGate.
type Gate struct {
	ch chan struct{}
}

// NewGate creates a ready-to-use single-concurrency Gate.
func NewGate() Gate {
	return Gate{ch: make(chan struct{}, 1)}
}

// Acquire blocks until the gate is acquired or ctx is canceled.
func (g Gate) Acquire(ctx context.Context) error {
	if g.ch == nil {
		panic("syncx: uninitialized Gate; use NewGate")
	}
	select {
	case g.ch <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-g.ch
		return err
	}
	return nil
}

// Release frees the gate acquired by a prior Acquire call.
func (g Gate) Release() {
	if g.ch == nil {
		panic("syncx: uninitialized Gate; use NewGate")
	}
	<-g.ch
}
