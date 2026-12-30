package etcd

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/fastabc/fastkit/objstore"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

const scanPageSize = 128

// scanRange uses only one bounded page of physical keys at a time. Physical
// order is (escaped kind,scope,name), not the public logical order: do not
// push the requested result limit before decoded matching and ranking.
func (s *Store) scanRange(ctx context.Context, prefix string, keysOnly bool, revision int64, visit func(*mvccpb.KeyValue) error) (int64, error) {
	ctx, done := s.requestContext(ctx)
	defer done()
	end := clientv3.GetPrefixRangeEnd(prefix)
	start := prefix
	for {
		opts := []clientv3.OpOption{clientv3.WithRange(end), clientv3.WithLimit(scanPageSize), clientv3.WithSort(clientv3.SortByKey, clientv3.SortAscend)}
		if revision != 0 {
			opts = append(opts, clientv3.WithRev(revision))
		}
		if keysOnly {
			opts = append(opts, clientv3.WithKeysOnly())
		}
		resp, err := s.client.Get(ctx, start, opts...)
		if err != nil {
			return 0, err
		}
		if revision == 0 {
			revision = resp.Header.Revision
		}
		for _, kv := range resp.Kvs {
			if err := visit(kv); err != nil {
				return 0, err
			}
		}
		if !resp.More {
			return revision, nil
		}
		if len(resp.Kvs) == 0 {
			return 0, errors.New("objstore/etcd: empty non-final range page")
		}
		start = string(resp.Kvs[len(resp.Kvs)-1].Key) + "\x00"
	}
}

// top maintains a max-heap of at most the first k decoded keys, without
// allocating k up front. An unlimited query keeps its entire result.
type top[T any] struct {
	items []T
	limit int
	key   func(T) objstore.Key
}

func newTop[T any](limit int, key func(T) objstore.Key) *top[T] {
	return &top[T]{items: []T{}, limit: limit, key: key}
}

func (h *top[T]) cmp(a, b T) int {
	x, y := h.key(a), h.key(b)
	if n := cmp.Compare(x.Scope, y.Scope); n != 0 {
		return n
	}
	if n := cmp.Compare(x.Kind, y.Kind); n != 0 {
		return n
	}
	return cmp.Compare(x.Name, y.Name)
}

func (h *top[T]) add(v T) {
	if h.limit <= 0 {
		h.items = append(h.items, v)
		return
	}
	if len(h.items) < h.limit {
		h.items = append(h.items, v)
		for i := len(h.items) - 1; i > 0; {
			parent := (i - 1) / 2
			if h.cmp(h.items[parent], h.items[i]) >= 0 {
				break
			}
			h.items[parent], h.items[i] = h.items[i], h.items[parent]
			i = parent
		}
		return
	}
	if h.cmp(v, h.items[0]) >= 0 {
		return
	}
	h.items[0] = v
	for i := 0; i < len(h.items)/2; {
		child := i*2 + 1
		if child+1 < len(h.items) && h.cmp(h.items[child+1], h.items[child]) > 0 {
			child++
		}
		if h.cmp(h.items[i], h.items[child]) >= 0 {
			break
		}
		h.items[i], h.items[child] = h.items[child], h.items[i]
		i = child
	}
}

func (h *top[T]) sorted() []T { slices.SortFunc(h.items, h.cmp); return h.items }
