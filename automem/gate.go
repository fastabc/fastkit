package automem

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
)

var (
	// ErrConcurrencyLimit indicates that the maximum inflight concurrency was reached.
	ErrConcurrencyLimit = errors.New("automem: concurrency limit exceeded")

	// ErrMemoryDanger indicates that real memory usage exceeded the danger watermark (>85%).
	ErrMemoryDanger = errors.New("automem: fast-fail under danger memory watermark")
)

// ByteBudget tracks byte-level memory consumption for in-memory caches so cache
// capacity is enforced by bytes rather than solely by key count.
type ByteBudget struct {
	maxBytes  atomic.Int64
	usedBytes atomic.Int64
}

// NewByteBudget creates a ByteBudget capped at maxBytes (<=0 means unlimited).
func NewByteBudget(maxBytes int64) *ByteBudget {
	b := &ByteBudget{}
	b.maxBytes.Store(maxBytes)
	return b
}

// ForceAdd adds n bytes unconditionally and returns the number of bytes over
// maxBytes (>0 means the caller should evict at least that many bytes).
// The representable accounting ceiling is math.MaxInt64; additions beyond it
// saturate rather than wrapping into a negative balance.
func (b *ByteBudget) ForceAdd(n int64) int64 {
	if b == nil || n <= 0 {
		return 0
	}
	var used int64
	for {
		cur := b.usedBytes.Load()
		if cur > math.MaxInt64-n {
			used = math.MaxInt64
		} else {
			used = cur + n
		}
		if b.usedBytes.CompareAndSwap(cur, used) {
			break
		}
	}
	maxB := b.maxBytes.Load()
	if maxB > 0 && used > maxB {
		return used - maxB
	}
	return 0
}

// MaxBytes returns the configured byte ceiling.
func (b *ByteBudget) MaxBytes() int64 {
	if b == nil {
		return 0
	}
	return b.maxBytes.Load()
}

// Release subtracts n bytes from the active budget, clamping at 0.
func (b *ByteBudget) Release(n int64) {
	if b == nil || n <= 0 {
		return
	}
	for {
		cur := b.usedBytes.Load()
		next := cur - n
		if next < 0 {
			next = 0
		}
		if b.usedBytes.CompareAndSwap(cur, next) {
			return
		}
	}
}

// Reset zeroes the tracked byte usage (e.g. on full cache flush).
func (b *ByteBudget) Reset() {
	if b == nil {
		return
	}
	b.usedBytes.Store(0)
}

// SetMaxBytes updates the byte ceiling atomically.
func (b *ByteBudget) SetMaxBytes(maxBytes int64) {
	if b == nil {
		return
	}
	b.maxBytes.Store(maxBytes)
}

// TryAdd reserves n bytes if doing so stays within maxBytes.
func (b *ByteBudget) TryAdd(n int64) bool {
	if b == nil || n <= 0 {
		return true
	}
	for {
		cur := b.usedBytes.Load()
		maxB := b.maxBytes.Load()
		if cur > math.MaxInt64-n || (maxB > 0 && (n > maxB || cur > maxB-n)) {
			return false
		}
		if b.usedBytes.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

// UsedBytes returns the currently accounted cache bytes.
func (b *ByteBudget) UsedBytes() int64 {
	if b == nil {
		return 0
	}
	return b.usedBytes.Load()
}

// PressureSource reports whether memory usage has entered the Danger watermark.
type PressureSource interface {
	IsDanger() bool
}

type pressureHolder struct {
	src PressureSource
}

// Gate provides lock-free entry admission control combining a concurrency cap
// with automatic fast-fail when a bound Monitor or PressureSource enters
// StateDanger (>85%).
type Gate struct {
	inflight       atomic.Int64
	limit          atomic.Int64
	monitor        atomic.Pointer[Monitor]
	pressure       atomic.Pointer[pressureHolder]
	rejectedDanger atomic.Uint64
	rejectedLimit  atomic.Uint64
}

// NewGate constructs a lock-free Gate with maxInflight capacity (<=0 means
// unlimited concurrency while still enforcing Monitor StateDanger fast-fail).
func NewGate(maxInflight int64, monitor *Monitor) *Gate {
	g := &Gate{}
	g.limit.Store(maxInflight)
	if monitor != nil {
		g.monitor.Store(monitor)
	}
	return g
}

// NewGateWithPressure constructs a lock-free Gate backed by any PressureSource
// interface (such as core.MemoryPressure) without requiring *Monitor.
func NewGateWithPressure(maxInflight int64, src PressureSource) *Gate {
	g := &Gate{}
	g.limit.Store(maxInflight)
	if src != nil {
		g.pressure.Store(&pressureHolder{src: src})
	}
	return g
}

// SetPressure binds or clears the PressureSource consulted by Admit.
func (g *Gate) SetPressure(src PressureSource) {
	if g == nil {
		return
	}
	if src == nil {
		g.pressure.Store(nil)
		return
	}
	g.pressure.Store(&pressureHolder{src: src})
}

// Admit checks the bound Monitor or PressureSource for StateDanger first, then
// atomically claims one concurrency slot. Callers must invoke Release() when
// Admit() returns nil.
func (g *Gate) Admit() error {
	if g == nil {
		return nil
	}
	if mon := g.monitor.Load(); mon != nil && mon.IsDanger() {
		g.rejectedDanger.Add(1)
		return ErrMemoryDanger
	}
	if ph := g.pressure.Load(); ph != nil && ph.src != nil && ph.src.IsDanger() {
		g.rejectedDanger.Add(1)
		return ErrMemoryDanger
	}
	return g.AdmitBypassDanger()
}

// AdmitBypassDanger claims one concurrency slot without checking StateDanger
// (used for high-priority/diagnostic operations that must remain reachable).
func (g *Gate) AdmitBypassDanger() error {
	if g == nil {
		return nil
	}
	limit := g.limit.Load()
	if limit <= 0 {
		g.inflight.Add(1)
		return nil
	}
	for {
		cur := g.inflight.Load()
		if cur >= limit {
			g.rejectedLimit.Add(1)
			return ErrConcurrencyLimit
		}
		if g.inflight.CompareAndSwap(cur, cur+1) {
			return nil
		}
	}
}

// InFlight returns the number of currently admitted operations.
func (g *Gate) InFlight() int64 {
	if g == nil {
		return 0
	}
	return g.inflight.Load()
}

// Limit returns the active concurrency ceiling.
func (g *Gate) Limit() int64 {
	if g == nil {
		return 0
	}
	return g.limit.Load()
}

// Monitor returns the currently bound watermark Monitor, if any.
func (g *Gate) Monitor() *Monitor {
	if g == nil {
		return nil
	}
	return g.monitor.Load()
}

// RejectedDanger returns total admissions fast-failed due to StateDanger (>85%).
func (g *Gate) RejectedDanger() uint64 {
	if g == nil {
		return 0
	}
	return g.rejectedDanger.Load()
}

// RejectedLimit returns total admissions rejected due to hitting maxInflight.
func (g *Gate) RejectedLimit() uint64 {
	if g == nil {
		return 0
	}
	return g.rejectedLimit.Load()
}

// Release frees one slot previously acquired via Admit or AdmitBypassDanger.
func (g *Gate) Release() {
	if g == nil {
		return
	}
	g.inflight.Add(-1)
}

// SetLimit dynamically updates the maximum inflight concurrency cap.
func (g *Gate) SetLimit(maxInflight int64) {
	if g == nil {
		return
	}
	g.limit.Store(maxInflight)
}

// SetMonitor binds or replaces the watermark Monitor consulted by Admit.
func (g *Gate) SetMonitor(m *Monitor) {
	if g == nil {
		return
	}
	g.monitor.Store(m)
}

// Semaphore bounds concurrent worker execution with context-aware backpressure
// and optional Danger-watermark fast-fail.
type Semaphore struct {
	monitor *Monitor
	tokens  chan struct{}
}

// NewSemaphore creates a bounded Semaphore with capacity n (minimum 1).
func NewSemaphore(n int, monitor *Monitor) *Semaphore {
	if n <= 0 {
		n = 1
	}
	return &Semaphore{
		monitor: monitor,
		tokens:  make(chan struct{}, n),
	}
}

// Acquire blocks until a slot is available, ctx is cancelled, or Monitor enters StateDanger.
func (s *Semaphore) Acquire(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.monitor != nil && s.monitor.IsDanger() {
		return ErrMemoryDanger
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.monitor.dangerSignal():
		return ErrMemoryDanger
	case s.tokens <- struct{}{}:
	}
	if err := ctx.Err(); err != nil {
		s.Release()
		return err
	}
	if s.monitor != nil && s.monitor.IsDanger() {
		s.Release()
		return ErrMemoryDanger
	}
	return nil
}

// InFlight returns the number of currently held semaphore tokens.
func (s *Semaphore) InFlight() int {
	if s == nil {
		return 0
	}
	return len(s.tokens)
}

// Limit returns the capacity of the semaphore.
func (s *Semaphore) Limit() int {
	if s == nil {
		return 0
	}
	return cap(s.tokens)
}

// Release frees one semaphore token previously acquired via Acquire or TryAcquire.
func (s *Semaphore) Release() {
	if s == nil {
		return
	}
	<-s.tokens
}

// TryAcquire attempts to acquire a semaphore slot without blocking.
func (s *Semaphore) TryAcquire() error {
	if s == nil {
		return nil
	}
	if s.monitor != nil && s.monitor.IsDanger() {
		return ErrMemoryDanger
	}
	select {
	case s.tokens <- struct{}{}:
		return nil
	default:
		return ErrConcurrencyLimit
	}
}
