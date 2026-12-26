package memengine

import (
	"context"
	"slices"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

// revisionRing is an O(1) circular ring buffer holding recent RevisionBatches
// for WatchFrom replay without O(H) slice shifting on every commit.
type revisionRing struct {
	buf   []objstore.RevisionBatch
	head  int
	count int
	floor int64
}

func newRevisionRing(capacity int) revisionRing {
	if capacity <= 0 {
		return revisionRing{}
	}
	return revisionRing{buf: make([]objstore.RevisionBatch, capacity)}
}

func (r *revisionRing) reset(floor int64) {
	clear(r.buf)
	r.head = 0
	r.count = 0
	r.floor = floor
}

func (r *revisionRing) invalidate(currentVersion int64) {
	if currentVersion > r.floor {
		r.floor = currentVersion
	}
	clear(r.buf)
	r.head = 0
	r.count = 0
}

func (r *revisionRing) push(batch objstore.RevisionBatch) {
	if len(r.buf) == 0 {
		if batch.Revision > r.floor {
			r.floor = batch.Revision
		}
		return
	}
	if r.count < len(r.buf) {
		idx := (r.head + r.count) % len(r.buf)
		r.buf[idx] = batch
		r.count++
		return
	}
	if oldest := r.buf[r.head].Revision; oldest > r.floor {
		r.floor = oldest
	}
	r.buf[r.head] = batch
	r.head = (r.head + 1) % len(r.buf)
}

func (r *revisionRing) replayAfter(afterRevision int64, ranges []objstore.Range) ([]objstore.RevisionBatch, bool) {
	if afterRevision < r.floor {
		return nil, false
	}
	if r.count == 0 {
		return nil, true
	}
	var out []objstore.RevisionBatch
	capBuf := len(r.buf)
	for i := range r.count {
		b := r.buf[(r.head+i)%capBuf]
		if b.Revision <= afterRevision {
			continue
		}
		filtered := objstore.FilterRevision(b, ranges)
		if len(filtered.Events) > 0 {
			out = append(out, filtered)
		}
	}
	return out, true
}

// View implements objstore.Store.
func (e *Engine) View(ctx context.Context, ranges []objstore.Range) (objstore.View, error) {
	for _, r := range ranges {
		if err := r.Validate(); err != nil {
			return objstore.View{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return objstore.View{}, err
	}
	now := time.Now()
	e.mu.RLock()
	if e.canReadFastLocked(now) {
		view := objstore.View{Revision: e.version, Objects: make(map[objstore.Range][]objstore.Object, len(ranges))}
		for _, r := range ranges {
			view.Objects[r] = e.scanRangeLocked(r)
		}
		e.mu.RUnlock()
		return view, nil
	}
	e.mu.RUnlock()

	unlock := e.lockForWrite()
	defer unlock()
	if err := e.ensureReadyLocked(time.Now()); err != nil {
		return objstore.View{}, err
	}
	view := objstore.View{Revision: e.version, Objects: make(map[objstore.Range][]objstore.Object, len(ranges))}
	for _, r := range ranges {
		view.Objects[r] = e.scanRangeLocked(r)
	}
	return view, nil
}

// Watch implements objstore.Store.
func (e *Engine) Watch(ctx context.Context, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	if err := objstore.ValidateWatchRanges(ranges); err != nil {
		return nil, err
	}
	ch := make(chan objstore.RevisionBatch, e.watchBuffer)
	select {
	case <-ctx.Done():
		close(ch)
		return ch, nil
	default:
	}
	now := time.Now()
	e.mu.Lock()
	if !e.canReadFastLocked(now) {
		e.mu.Unlock()
		unlock := e.lockForWrite()
		if err := e.ensureReadyLocked(time.Now()); err != nil {
			unlock()
			close(ch)
			return ch, err
		}
		id := e.nextWatcherID
		e.nextWatcherID++
		w := revisionWatcher{
			ranges: slices.Clone(ranges),
			ch:     ch,
			done:   make(chan struct{}),
		}
		e.watchers[id] = w
		unlock()
		go func() {
			select {
			case <-ctx.Done():
				e.mu.Lock()
				e.closeWatchLocked(id)
				e.mu.Unlock()
			case <-w.done:
			}
		}()
		return ch, nil
	}
	id := e.nextWatcherID
	e.nextWatcherID++
	w := revisionWatcher{
		ranges: slices.Clone(ranges),
		ch:     ch,
		done:   make(chan struct{}),
	}
	e.watchers[id] = w
	e.mu.Unlock()

	go func() {
		select {
		case <-ctx.Done():
			e.mu.Lock()
			e.closeWatchLocked(id)
			e.mu.Unlock()
		case <-w.done:
		}
	}()
	return ch, nil
}

// WatchFrom implements objstore.ResumeWatcher, replaying retained revisions
// strictly greater than afterRevision and streaming subsequent commits.
// If afterRevision precedes retained history, WatchFrom returns a closed
// channel with a nil error so callers resync via View.
func (e *Engine) WatchFrom(ctx context.Context, afterRevision int64, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	if err := objstore.ValidateWatchRanges(ranges); err != nil {
		return nil, err
	}
	if afterRevision < 0 {
		return nil, objstore.ErrInvalidRevision
	}
	select {
	case <-ctx.Done():
		ch := make(chan objstore.RevisionBatch)
		close(ch)
		return ch, nil
	default:
	}
	now := time.Now()
	var unlock func()
	e.mu.Lock()
	if e.canReadFastLocked(now) {
		unlock = e.mu.Unlock
	} else {
		e.mu.Unlock()
		unlock = e.lockForWrite()
		if err := e.ensureReadyLocked(time.Now()); err != nil {
			unlock()
			ch := make(chan objstore.RevisionBatch)
			close(ch)
			return ch, err
		}
	}
	replay, ok := e.history.replayAfter(afterRevision, ranges)
	if !ok {
		unlock()
		ch := make(chan objstore.RevisionBatch)
		close(ch)
		return ch, nil
	}
	ch := make(chan objstore.RevisionBatch, max(e.watchBuffer, len(replay)))
	for _, b := range replay {
		ch <- b
	}
	id := e.nextWatcherID
	e.nextWatcherID++
	w := revisionWatcher{
		ranges:      slices.Clone(ranges),
		minRevision: max(afterRevision, e.version),
		ch:          ch,
		done:        make(chan struct{}),
	}
	e.watchers[id] = w
	unlock()

	go func() {
		select {
		case <-ctx.Done():
			e.mu.Lock()
			e.closeWatchLocked(id)
			e.mu.Unlock()
		case <-w.done:
		}
	}()
	return ch, nil
}

// DroppedWatchEvents returns how many watch batches were dropped due to slow consumers.
func (e *Engine) DroppedWatchEvents() int64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.droppedWatchEvents
}

func (e *Engine) broadcastObjectEventLocked(ev objstore.Event) {
	e.broadcastRevisionLocked(objstore.RevisionBatch{
		Revision: ev.Object.Revision,
		Events:   []objstore.Event{ev},
	})
}

func (e *Engine) broadcastRevisionLocked(batch objstore.RevisionBatch) {
	if len(batch.Events) > 0 {
		e.history.push(objstore.FilterRevision(batch, nil))
	}
	for id, w := range e.watchers {
		if batch.Revision <= w.minRevision {
			continue
		}
		filtered := objstore.FilterRevision(batch, w.ranges)
		if len(filtered.Events) == 0 {
			continue
		}
		select {
		case w.ch <- filtered:
		default:
			e.droppedWatchEvents++
			e.closeWatchLocked(id)
		}
	}
}

func (e *Engine) closeWatchLocked(id uint64) {
	if w, ok := e.watchers[id]; ok {
		delete(e.watchers, id)
		close(w.ch)
		close(w.done)
	}
}

func (e *Engine) invalidateWatchesLocked() {
	e.history.invalidate(e.version)
	for id := range e.watchers {
		e.closeWatchLocked(id)
	}
}
