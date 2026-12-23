package syncx

import (
	"context"
	"testing"
	"time"
)

func TestBackoffBoundsAndReset(t *testing.T) {
	b := &Backoff{Base: 10 * time.Millisecond, Max: 40 * time.Millisecond}
	for range 10 {
		d := b.Next()
		if d < 5*time.Millisecond || d > 40*time.Millisecond {
			t.Fatalf("delay %v out of expected bounds", d)
		}
	}
	b.Reset()
	d := b.Next()
	if d < 5*time.Millisecond || d >= 10*time.Millisecond {
		t.Fatalf("after Reset, delay = %v, want [5ms, 10ms)", d)
	}
}

func TestBackoffWaitCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := &Backoff{Base: time.Second, Max: time.Second}
	if err := b.Wait(ctx); err != context.Canceled {
		t.Fatalf("Wait err = %v, want context.Canceled", err)
	}
}
