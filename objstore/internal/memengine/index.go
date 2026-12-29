package memengine

import (
	"cmp"
	"slices"
	"strings"

	"github.com/fastabc/fastkit/objstore"
)

func (e *Engine) putIndexLocked(obj objstore.Object) {
	_, existed := e.objects[obj.Key]
	e.objects[obj.Key] = obj
	if existed {
		return
	}
	sm := e.byScope[obj.Key.Scope]
	if sm == nil {
		sm = make(map[objstore.Key]struct{})
		e.byScope[obj.Key.Scope] = sm
	}
	sm[obj.Key] = struct{}{}

	km := e.byKind[obj.Key.Kind]
	if km == nil {
		km = make(map[objstore.Key]struct{})
		e.byKind[obj.Key.Kind] = km
	}
	km[obj.Key] = struct{}{}

	sk := scopeKindKey{scope: obj.Key.Scope, kind: obj.Key.Kind}
	names := e.byScopeKind[sk]
	idx, found := slices.BinarySearch(names, obj.Key.Name)
	if !found {
		e.byScopeKind[sk] = slices.Insert(names, idx, obj.Key.Name)
	}
}

func (e *Engine) deleteIndexLocked(key objstore.Key) {
	if _, existed := e.objects[key]; !existed {
		return
	}
	delete(e.objects, key)
	if sm := e.byScope[key.Scope]; sm != nil {
		delete(sm, key)
		if len(sm) == 0 {
			delete(e.byScope, key.Scope)
		}
	}
	if km := e.byKind[key.Kind]; km != nil {
		delete(km, key)
		if len(km) == 0 {
			delete(e.byKind, key.Kind)
		}
	}
	sk := scopeKindKey{scope: key.Scope, kind: key.Kind}
	if names := e.byScopeKind[sk]; len(names) > 0 {
		if idx, found := slices.BinarySearch(names, key.Name); found {
			names = slices.Delete(names, idx, idx+1)
			if len(names) == 0 {
				delete(e.byScopeKind, sk)
			} else {
				e.byScopeKind[sk] = names
			}
		}
	}
}

// scanProjectedLocked keeps the sorted scope/kind index fast path allocation
// efficient, while limiting before copying payloads for broader queries.
func scanProjectedLocked[T any](e *Engine, r objstore.Range, project func(objstore.Object) T, order func([]T)) []T {
	if r.Scope != "" && r.Kind != "" {
		names := e.byScopeKind[scopeKindKey{scope: r.Scope, kind: r.Kind}]
		start := 0
		if r.NamePrefix != "" {
			start, _ = slices.BinarySearch(names, r.NamePrefix)
		}
		capacity := len(names) - start
		if r.Limit > 0 {
			capacity = min(capacity, r.Limit)
		}
		// Prefix selection may match only a fraction of the suffix.
		if r.NamePrefix != "" {
			capacity = min(capacity, 64)
		}
		out := make([]T, 0, capacity)
		for _, name := range names[start:] {
			if r.NamePrefix != "" && !strings.HasPrefix(name, r.NamePrefix) {
				break
			}
			obj, ok := e.objects[objstore.Key{Scope: r.Scope, Kind: r.Kind, Name: name}]
			if !ok {
				continue
			}
			out = append(out, project(obj))
			if r.Limit > 0 && len(out) == r.Limit {
				break
			}
		}
		return out
	}
	var keys map[objstore.Key]struct{}
	switch {
	case r.Kind != "":
		keys = e.byKind[r.Kind]
	case r.Scope != "":
		keys = e.byScope[r.Scope]
	}
	all := r.Scope == "" && r.Kind == ""
	capacity := len(keys)
	if all {
		capacity = len(e.objects)
	}
	if r.Limit == 0 {
		out := make([]T, 0, capacity)
		if all {
			for k, obj := range e.objects {
				if r.Matches(k) {
					out = append(out, project(obj))
				}
			}
		} else {
			for k := range keys {
				if r.Matches(k) {
					if obj, ok := e.objects[k]; ok {
						out = append(out, project(obj))
					}
				}
			}
		}
		order(out)
		return out
	}
	// Filtering and sorting decoded keys first ensures a small Limit never
	// causes full-data or label copies for matches outside the returned set.
	// For broad small limits, keep the smallest keys in a max-heap.
	// Near the candidate count a single full sort is cheaper.
	bounded := r.Limit <= capacity/4
	if bounded {
		capacity = r.Limit
	}
	matched := make([]objstore.Key, 0, capacity)
	consider := func(k objstore.Key) {
		if !r.Matches(k) {
			return
		}
		if !bounded || len(matched) < r.Limit {
			matched = append(matched, k)
			if bounded && len(matched) == r.Limit {
				for i := len(matched)/2 - 1; i >= 0; i-- {
					siftDown(matched, i)
				}
			}
		} else if compareKey(k, matched[0]) < 0 {
			matched[0] = k
			siftDown(matched, 0)
		}
	}
	if all {
		for k := range e.objects {
			consider(k)
		}
	} else {
		for k := range keys {
			consider(k)
		}
	}
	slices.SortFunc(matched, compareKey)
	out := make([]T, 0, min(len(matched), r.Limit))
	for _, k := range matched[:min(len(matched), r.Limit)] {
		if obj, ok := e.objects[k]; ok {
			out = append(out, project(obj))
		}
	}
	return out
}

func (e *Engine) scanRangeLocked(r objstore.Range) []objstore.Object {
	return scanProjectedLocked(e, r, func(obj objstore.Object) objstore.Object {
		if r.KeysOnly {
			return objstore.Object{Key: obj.Key, Revision: obj.Revision}
		}
		return obj.Clone()
	}, objstore.SortObjects)
}

func (e *Engine) scanMetaLocked(r objstore.Range) []objstore.ObjectMeta {
	return scanProjectedLocked(e, r, func(obj objstore.Object) objstore.ObjectMeta {
		if r.KeysOnly {
			return objstore.ObjectMeta{Key: obj.Key, Revision: obj.Revision}
		}
		return obj.Meta()
	}, objstore.SortObjectMeta)
}

func compareKey(a, b objstore.Key) int {
	if c := cmp.Compare(a.Scope, b.Scope); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
		return c
	}
	return cmp.Compare(a.Name, b.Name)
}

func siftDown(keys []objstore.Key, i int) {
	for i < len(keys)/2 {
		child := 2*i + 1
		if child+1 < len(keys) && compareKey(keys[child], keys[child+1]) < 0 {
			child++
		}
		if compareKey(keys[i], keys[child]) >= 0 {
			return
		}
		keys[i], keys[child] = keys[child], keys[i]
		i = child
	}
}
