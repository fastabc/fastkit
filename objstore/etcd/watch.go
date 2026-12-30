package etcd

import (
	"context"
	"fmt"
	"slices"

	"github.com/fastabc/fastkit/objstore"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// Watch implements objstore.Store, pushing single-range Kind/Scope/NamePrefix
// filters into etcd's watch prefix while filtering multi-range watches cleanly.
func (s *Store) Watch(ctx context.Context, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	if err := objstore.ValidateWatchRanges(ranges); err != nil {
		return nil, err
	}
	prefix := s.watchPrefix(ranges)
	rpcCtx, done := s.requestContext(ctx)
	resp, err := s.client.Get(rpcCtx, prefix, clientv3.WithPrefix(), clientv3.WithKeysOnly(), clientv3.WithLimit(1))
	done()
	if err != nil {
		out := make(chan objstore.RevisionBatch)
		close(out)
		return out, err
	}
	return s.WatchFrom(ctx, resp.Header.Revision, ranges...)
}

// WatchFrom implements objstore.ResumeWatcher using native etcd WithRev so
// callers can resume without gaps after a View snapshot. If afterRevision has
// been compacted on the etcd server, the returned channel closes cleanly.
func (s *Store) WatchFrom(ctx context.Context, afterRevision int64, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	if err := objstore.ValidateWatchRanges(ranges); err != nil {
		return nil, err
	}
	if afterRevision < 0 {
		return nil, objstore.ErrInvalidRevision
	}
	buf := s.watchBuffer
	if buf <= 0 {
		buf = defaultWatchBuffer
	}
	out := make(chan objstore.RevisionBatch, buf)
	select {
	case <-ctx.Done():
		close(out)
		return out, nil
	default:
	}
	prefix := s.watchPrefix(ranges)
	watchCtx, cancel := s.lifetimeContext(ctx)
	watch := s.client.Watch(watchCtx, prefix, clientv3.WithPrefix(), clientv3.WithRev(afterRevision+1))
	filter := slices.Clone(ranges)
	go func() {
		defer cancel()
		s.streamBatches(watchCtx, watch, out, afterRevision, filter)
	}()
	return out, nil
}

func (s *Store) watchPrefix(ranges []objstore.Range) string {
	if len(ranges) == 1 && ranges[0].Kind != "" {
		return s.objectListPrefix(ranges[0])
	}
	return s.objectsRoot()
}

func (s *Store) streamBatches(
	ctx context.Context,
	watch clientv3.WatchChan,
	out chan objstore.RevisionBatch,
	last int64,
	ranges []objstore.Range,
) {
	defer close(out)
	for response := range watch {
		if response.Err() != nil || response.Canceled {
			return
		}
		batches, err := s.revisionBatches(response.Events, last, ranges)
		if err != nil {
			return
		}
		for _, batch := range batches {
			last = batch.Revision
			if len(batch.Events) == 0 {
				continue
			}
			select {
			case out <- batch:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (s *Store) revisionBatches(events []*clientv3.Event, last int64, ranges []objstore.Range) ([]objstore.RevisionBatch, error) {
	var batches []objstore.RevisionBatch
	for _, ev := range events {
		if ev == nil || ev.Kv == nil {
			return nil, fmt.Errorf("objstore/etcd: missing watch event key")
		}
		revision := ev.Kv.ModRevision
		if len(batches) == 0 || batches[len(batches)-1].Revision != revision {
			if revision <= last {
				return nil, fmt.Errorf("objstore/etcd: non-increasing watch revision %d", revision)
			}
			batches = append(batches, objstore.RevisionBatch{Revision: revision})
			last = revision
		}
		mapped, err := s.mapWatchEvent(ev)
		if err != nil {
			return nil, err
		}
		if objstore.MatchesAnyRange(mapped.Object.Key, ranges) {
			batch := &batches[len(batches)-1]
			batch.Events = append(batch.Events, mapped)
		}
	}
	return batches, nil
}
