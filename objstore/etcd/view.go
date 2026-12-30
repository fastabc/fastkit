package etcd

import (
	"context"

	"github.com/fastabc/fastkit/objstore"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// View pins every range read after the first to that first read's revision so
// multi-range snapshots never mix revisions.
func (s *Store) View(ctx context.Context, ranges []objstore.Range) (objstore.View, error) {
	view := objstore.View{Objects: make(map[objstore.Range][]objstore.Object, len(ranges))}
	if len(ranges) == 0 {
		ctx, done := s.requestContext(ctx)
		defer done()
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
	out := make(map[objstore.Range]*top[objstore.Object], len(view.Objects))
	for r := range view.Objects {
		out[r] = newTop(r.Limit, func(v objstore.Object) objstore.Key { return v.Key })
	}
	for _, prefix := range prefixes {
		keysOnly := true
		for _, r := range groups[prefix] {
			if !r.KeysOnly {
				keysOnly = false
				break
			}
		}
		rev, err := s.scanRange(ctx, prefix, keysOnly, view.Revision, func(kv *mvccpb.KeyValue) error {
			obj, err := s.decodeRangeKV(kv, keysOnly)
			if err != nil {
				return err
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
				out[r].add(owned)
				assigned = true
			}
			return nil
		})
		if err != nil {
			return objstore.View{}, err
		}
		view.Revision = rev
	}
	for r, x := range out {
		view.Objects[r] = x.sorted()
	}
	return view, nil
}
