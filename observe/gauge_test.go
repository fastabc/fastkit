package observe

import (
	"math"
	"sync"
	"testing"
)

func TestGaugeAtomicAdd(t *testing.T) {
	var g Gauge
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Go(func() {
			for j := 0; j < 1000; j++ {
				g.Inc()
				g.Dec()
				if err := g.Add(-0.5); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if got := g.Value(); got != -8000 {
		t.Fatalf("concurrent gauge: got %v", got)
	}
	if g.Set(math.MaxFloat64) != nil || g.Add(math.MaxFloat64) == nil || g.Add(math.NaN()) == nil || g.Value() != math.MaxFloat64 {
		t.Fatal("invalid update changed gauge")
	}
}
