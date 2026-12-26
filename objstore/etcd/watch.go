package etcd

import (
	"context"
	"fmt"
	"slices"

	"github.com/fastabc/fastkit/objstore"
	clientv3 "go.etcd.io/etcd/client/v3"
)

const watchBuffer = 256

// Watch implements objstore.Store, pushing single-range Kind/Scope/NamePrefix
// filters into etcd's watch prefix while filtering multi-range watches cleanly.
func (s *Store) Watch(ctx context.Context, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	out := make(chan objstore.RevisionBatch, watchBuffer)
	prefix := s.objectsRoot()
	if len(ranges) == 1 && ranges[0].Kind != "" {
		prefix = s.objectListPrefix(ranges[0])
	}
	resp, err := s.client.Get(ctx, prefix, clientv3.WithPrefix(), clientv3.WithKeysOnly(), clientv3.WithLimit(1))
	if err != nil {
		close(out)
		return out, err
	}
	watchCtx, cancel := context.WithCancel(ctx)
	watch := s.client.Watch(watchCtx, prefix, clientv3.WithPrefix(), clientv3.WithRev(resp.Header.Revision+1))
	filter := slices.Clone(ranges)
	go func() {
		defer cancel()
		s.streamBatches(watchCtx, watch, out, resp.Header.Revision, filter)
	}()
	return out, nil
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
