package etcd

import (
	"context"

	"github.com/fastabc/fastkit/objstore"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// View pins every range read after the first to that first read's revision so
// multi-range snapshots never mix revisions.
func (s *Store) View(ctx context.Context, ranges []objstore.Range) (objstore.View, error) {
	view := objstore.View{Objects: make(map[objstore.Range][]objstore.Object, len(ranges))}
	if len(ranges) == 0 {
		resp, err := s.client.Get(ctx, s.objectsRoot(), clientv3.WithPrefix(), clientv3.WithLimit(1))
		if err != nil {
			return objstore.View{}, err
		}
		view.Revision = resp.Header.Revision
		return view, nil
	}
	groups := make(map[string][]objstore.Range)
	var prefixes []string
	for _, r := range ranges {
		if err := r.Validate(); err != nil {
			return objstore.View{}, err
		}
		if _, ok := view.Objects[r]; ok {
			continue
		}
		view.Objects[r] = []objstore.Object{}
		prefix := s.objectListPrefix(r)
		if len(groups[prefix]) == 0 {
			prefixes = append(prefixes, prefix)
		}
		groups[prefix] = append(groups[prefix], r)
	}
	for _, prefix := range prefixes {
		keysOnly := true
		for _, r := range groups[prefix] {
			if !r.KeysOnly {
				keysOnly = false
				break
			}
		}
		opts := rangeOptions(keysOnly)
		if view.Revision != 0 {
			opts = append(opts, clientv3.WithRev(view.Revision))
		}
		resp, err := s.client.Get(ctx, prefix, opts...)
		if err != nil {
			return objstore.View{}, err
		}
		if view.Revision == 0 {
			view.Revision = resp.Header.Revision
		}
		for _, kv := range resp.Kvs {
			obj, err := s.decodeRangeKV(kv, keysOnly)
			if err != nil {
				return objstore.View{}, err
			}
			assigned := false
			for _, r := range groups[prefix] {
				if !r.Matches(obj.Key) {
					continue
				}
				owned := obj
				if r.KeysOnly {
					owned = objstore.Object{Key: obj.Key, Revision: obj.Revision}
				} else if assigned {
					owned = obj.Clone()
				}
				view.Objects[r] = append(view.Objects[r], owned)
				assigned = true
			}
		}
	}
	for r, objects := range view.Objects {
		objstore.SortObjects(objects)
		if r.Limit > 0 && len(objects) > r.Limit {
			view.Objects[r] = objects[:r.Limit:r.Limit]
		}
	}
	return view, nil
}
