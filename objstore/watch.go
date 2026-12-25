package objstore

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
