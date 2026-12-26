package objstore

import (
	"context"
	"errors"
)

// ErrInvalidRevision indicates a negative revision passed to WatchFrom.
var ErrInvalidRevision = errors.New("objstore: invalid negative watch revision")

// EventType identifies a put or delete watch notification.
type EventType uint8

const (
	EventPut EventType = iota
	EventDelete
)

// Event describes one object mutation emitted in a RevisionBatch.
type Event struct {
	Type   EventType
	Object Object
}

// RevisionBatch contains all matching object events committed by one atomic
// transaction. Revision is strictly increasing within a watch stream, though
// it may skip revisions belonging to leases or unmatched objects.
type RevisionBatch struct {
	Revision int64
	Events   []Event
}

// MatchesAnyRange reports whether k matches at least one Range in ranges
// (an empty slice matches every key).
func MatchesAnyRange(k Key, ranges []Range) bool {
	if len(ranges) == 0 {
		return true
	}
	for _, r := range ranges {
		if r.Matches(k) {
			return true
		}
	}
	return false
}

// FilterRevision returns a cloned RevisionBatch containing only events whose
// keys match ranges (an empty ranges slice matches all events).
func FilterRevision(batch RevisionBatch, ranges []Range) RevisionBatch {
	if len(batch.Events) == 0 {
		return RevisionBatch{Revision: batch.Revision}
	}
	var out []Event
	for _, ev := range batch.Events {
		if !MatchesAnyRange(ev.Object.Key, ranges) {
			continue
		}
		cloned := ev
		cloned.Object = ev.Object.Clone()
		out = append(out, cloned)
	}
	return RevisionBatch{Revision: batch.Revision, Events: out}
}

// ResumeWatcher is an optional Store capability that streams committed
// revision batches strictly after afterRevision (typically obtained from View).
//
// If afterRevision is older than the backend's retained history window (for
// example compacted in etcd or evicted from an in-memory ring), WatchFrom
// returns a closed channel with a nil error so callers resync via View and
// resubscribe without silently missing revisions.
type ResumeWatcher interface {
	WatchFrom(ctx context.Context, afterRevision int64, ranges ...Range) (<-chan RevisionBatch, error)
}

// SupportsResumeWatch reports whether st and every wrapper in its Unwrapper
// chain implement ResumeWatcher so WatchFrom can resume without dropping
// wrapper semantics.
func SupportsResumeWatch(st Store) bool {
	for range maxUnwrapDepth {
		if st == nil {
			return false
		}
		if _, ok := st.(ResumeWatcher); !ok {
			return false
		}
		u, ok := st.(Unwrapper)
		if !ok {
			return true
		}
		st = u.Unwrap()
	}
	return false
}

// WatchFrom invokes st's ResumeWatcher fast path when every layer in st's
// wrapper chain supports resumption, returning errors.ErrUnsupported otherwise.
func WatchFrom(ctx context.Context, st Store, afterRevision int64, ranges ...Range) (<-chan RevisionBatch, error) {
	if err := ValidateWatchRanges(ranges); err != nil {
		return nil, err
	}
	if !SupportsResumeWatch(st) {
		return nil, errors.ErrUnsupported
	}
	rw, ok := st.(ResumeWatcher)
	if !ok {
		return nil, errors.ErrUnsupported
	}
	return rw.WatchFrom(ctx, afterRevision, ranges...)
}
