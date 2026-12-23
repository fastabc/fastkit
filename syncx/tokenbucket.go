package syncx

import (
	"math"
	"sync"
	"time"
)

// TokenBucket is a dynamically reconfigurable thread-safe token bucket limiter.
type TokenBucket struct {
	mu     sync.Mutex
	rps    float64
	burst  float64
	tokens float64
	last   time.Time
}

// NewTokenBucket creates a TokenBucket initialized full at now.
// When burst <= 0, burst defaults to max(1, ceil(rps)).
func NewTokenBucket(rps float64, burst int, now time.Time) *TokenBucket {
	b := effectiveBurst(rps, burst)
	return &TokenBucket{
		rps:    rps,
		burst:  b,
		tokens: b,
		last:   now,
	}
}

func effectiveBurst(rps float64, burst int) float64 {
	if burst > 0 {
		return float64(burst)
	}
	b := math.Ceil(rps)
	if b < 1 {
		b = 1
	}
	return b
}

// Configure updates rate and burst atomically while preserving remaining tokens
// (clamped to the new burst).
func (b *TokenBucket) Configure(rps float64, burst int, now time.Time) {
	nb := effectiveBurst(rps, burst)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.rps == rps && b.burst == nb {
		return
	}
	b.refillLocked(now)
	b.rps = rps
	b.burst = nb
	if b.tokens > b.burst {
		b.tokens = b.burst
	}
}

func (b *TokenBucket) refillLocked(now time.Time) {
	if now.After(b.last) {
		elapsed := now.Sub(b.last).Seconds()
		b.tokens = math.Min(b.burst, b.tokens+elapsed*b.rps)
		b.last = now
	}
}

// Allow consumes one token using time.Now().
func (b *TokenBucket) Allow() bool {
	return b.AllowAt(time.Now())
}

// AllowAt consumes one token at the supplied instant now.
func (b *TokenBucket) AllowAt(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refillLocked(now)
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
