package syncx

import (
	"sync"
	"sync/atomic"
	"time"
)

const coarseClockInterval = 250 * time.Millisecond

var (
	coarseNowNano atomic.Int64
	coarseOnce    sync.Once
)

// CoarseNowNano returns a lazily-started, 250ms-granularity cached UnixNano
// timestamp shared process-wide to eliminate per-packet time.Now() syscalls on
// high-throughput data-plane hot paths.
func CoarseNowNano() int64 {
	if ns := coarseNowNano.Load(); ns > 0 {
		return ns
	}
	coarseOnce.Do(func() {
		coarseNowNano.Store(time.Now().UnixNano())
		go func() {
			ticker := time.NewTicker(coarseClockInterval)
			defer ticker.Stop()
			for now := range ticker.C {
				coarseNowNano.Store(now.UnixNano())
			}
		}()
	})
	return coarseNowNano.Load()
}
