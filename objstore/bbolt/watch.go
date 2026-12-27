package bbolt

import (
	"context"
	"slices"
	"sync"

	"github.com/fastabc/fastkit/objstore"
)

const (
	defaultWatchBuffer  = 1024
	defaultWatchHistory = 1024
)

type watchSub struct {
	id     uint64
	ranges []objstore.Range
	ch     chan objstore.RevisionBatch
	closed bool
}

// watchHub retains a bounded ring of recent RevisionBatches and fans out live
// object mutations without holding full object snapshots in memory.
type watchHub struct {
	mu           sync.Mutex
	closed       bool
	baseRevision int64
	currentRev   int64
	maxHistory   int
	bufSize      int
	history      []objstore.RevisionBatch
	nextID       uint64
	subs         map[uint64]*watchSub
}

func newWatchHub(initialRev int64, maxHistory, bufSize int) *watchHub {
	if maxHistory <= 0 {
		maxHistory = defaultWatchHistory
	}
	if bufSize <= 0 {
		bufSize = defaultWatchBuffer
	}
	return &watchHub{
		baseRevision: initialRev,
		currentRev:   initialRev,
		maxHistory:   maxHistory,
		bufSize:      bufSize,
		subs:         make(map[uint64]*watchSub),
	}
}

func (h *watchHub) publish(batch objstore.RevisionBatch) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	if batch.Revision > h.currentRev {
		h.currentRev = batch.Revision
	}
	if len(batch.Events) == 0 {
		return
	}
	stored := objstore.FilterRevision(batch, nil)
	h.history = append(h.history, stored)
	if len(h.history) > h.maxHistory {
		evicted := h.history[0]
		h.history = h.history[1:]
		if evicted.Revision > h.baseRevision {
			h.baseRevision = evicted.Revision
		}
	}
	for id, sub := range h.subs {
		filtered := objstore.FilterRevision(stored, sub.ranges)
		if len(filtered.Events) == 0 {
			continue
		}
		select {
		case sub.ch <- filtered:
		default:
			// Slow consumer: close so caller resynchronizes via View.
			sub.closed = true
			close(sub.ch)
			delete(h.subs, id)
		}
	}
}

func (h *watchHub) advanceRevision(rev int64) {
	h.mu.Lock()
	if rev > h.currentRev {
		h.currentRev = rev
	}
	h.mu.Unlock()
}

func (h *watchHub) watch(ctx context.Context, ranges []objstore.Range) (<-chan objstore.RevisionBatch, error) {
	if err := objstore.ValidateWatchRanges(ranges); err != nil {
		return nil, err
	}
	h.mu.Lock()
	rev := h.currentRev
	h.mu.Unlock()
	return h.watchFrom(ctx, rev, ranges)
}

func (h *watchHub) watchFrom(ctx context.Context, afterRevision int64, ranges []objstore.Range) (<-chan objstore.RevisionBatch, error) {
	if err := objstore.ValidateWatchRanges(ranges); err != nil {
		return nil, err
	}
	if afterRevision < 0 {
		return nil, objstore.ErrInvalidRevision
	}
	out := make(chan objstore.RevisionBatch, h.bufSize)
	select {
	case <-ctx.Done():
		close(out)
		return out, nil
	default:
	}

	h.mu.Lock()
	if h.closed || afterRevision < h.baseRevision {
		h.mu.Unlock()
		close(out)
		return out, nil
	}

	// Collect buffered batches strictly after afterRevision.
	clonedRanges := slices.Clone(ranges)
	var replay []objstore.RevisionBatch
	for _, b := range h.history {
		if b.Revision <= afterRevision {
			continue
		}
		filtered := objstore.FilterRevision(b, clonedRanges)
		if len(filtered.Events) > 0 {
			replay = append(replay, filtered)
		}
	}
	if len(replay) > h.bufSize {
		// Cannot buffer full replay without blocking the publisher; close for resync.
		h.mu.Unlock()
		close(out)
		return out, nil
	}
	for _, b := range replay {
		out <- b
	}

	h.nextID++
	id := h.nextID
	sub := &watchSub{
		id:     id,
		ranges: clonedRanges,
		ch:     out,
	}
	h.subs[id] = sub
	h.mu.Unlock()

	context.AfterFunc(ctx, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if existing, ok := h.subs[id]; ok {
			delete(h.subs, id)
			if !existing.closed {
				existing.closed = true
				close(existing.ch)
			}
		}
	})
	return out, nil
}

func (h *watchHub) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for id, sub := range h.subs {
		delete(h.subs, id)
		if !sub.closed {
			sub.closed = true
			close(sub.ch)
		}
	}
}
