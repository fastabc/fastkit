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
	minRevision int64
	ranges      []objstore.Range
	ch          chan objstore.RevisionBatch
	stop        func() bool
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
	oldest       int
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

func (h *watchHub) publish(batch objstore.RevisionBatch, stops []func() bool) []func() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return stops
	}
	if batch.Revision > h.currentRev {
		h.currentRev = batch.Revision
	}
	if len(batch.Events) == 0 {
		return stops
	}
	stored := objstore.FilterRevision(batch, nil)
	if len(h.history) < h.maxHistory {
		h.history = append(h.history, stored)
	} else {
		h.baseRevision = h.history[h.oldest].Revision
		h.history[h.oldest] = stored
		h.oldest = (h.oldest + 1) % h.maxHistory
	}
	for id, sub := range h.subs {
		if stored.Revision <= sub.minRevision {
			continue
		}
		filtered := objstore.FilterRevision(stored, sub.ranges)
		if len(filtered.Events) == 0 {
			continue
		}
		select {
		case sub.ch <- filtered:
		default:
			// Slow consumer: close so caller resynchronizes via View.
			if stop := h.removeLocked(id); stop != nil {
				stops = append(stops, stop)
			}
		}
	}
	return stops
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
	for i := range h.history {
		b := h.history[(h.oldest+i)%len(h.history)]
		if b.Revision <= afterRevision {
			continue
		}
		filtered := objstore.FilterRevision(b, clonedRanges)
		if len(filtered.Events) == 0 {
			continue
		}
		if len(replay) == h.bufSize {
			// A partial replay would hide a gap from the subscriber.
			h.mu.Unlock()
			close(out)
			return out, nil
		}
		replay = append(replay, filtered)
	}
	for _, b := range replay {
		out <- b
	}

	h.nextID++
	id := h.nextID
	sub := &watchSub{
		minRevision: max(afterRevision, h.currentRev),
		ranges:      clonedRanges,
		ch:          out,
	}
	h.subs[id] = sub
	h.mu.Unlock()

	// Register outside the hub lock. Slow readers and Close may already
	// have removed the subscription by the time AfterFunc returns.
	stop := context.AfterFunc(ctx, func() {
		h.mu.Lock()
		h.removeLocked(id)
		h.mu.Unlock()
	})
	h.mu.Lock()
	attached := h.subs[id] == sub
	if attached {
		sub.stop = stop
	}
	h.mu.Unlock()
	if !attached {
		stop()
	}
	return out, nil
}

func (h *watchHub) removeLocked(id uint64) func() bool {
	sub := h.subs[id]
	if sub == nil {
		return nil
	}
	delete(h.subs, id)
	close(sub.ch)
	return sub.stop
}

func (h *watchHub) close() {
	h.mu.Lock()
	h.closed = true
	h.history = nil
	var stops []func() bool
	for id := range h.subs {
		if stop := h.removeLocked(id); stop != nil {
			stops = append(stops, stop)
		}
	}
	h.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
}
