package memengine

import (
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

func (e *Engine) scanRangeLocked(r objstore.Range) []objstore.Object {
	if r.Scope != "" && r.Kind != "" {
		names := e.byScopeKind[scopeKindKey{scope: r.Scope, kind: r.Kind}]
		if len(names) == 0 {
			return []objstore.Object{}
		}
		start := 0
		if r.NamePrefix != "" {
			start, _ = slices.BinarySearch(names, r.NamePrefix)
		}
		out := make([]objstore.Object, 0)
		for i := start; i < len(names); i++ {
			name := names[i]
			if r.NamePrefix != "" && !strings.HasPrefix(name, r.NamePrefix) {
				break
			}
			if obj, ok := e.objects[objstore.Key{Scope: r.Scope, Kind: r.Kind, Name: name}]; ok {
				out = append(out, obj.Clone())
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
	default:
		if len(e.objects) == 0 {
			return []objstore.Object{}
		}
		out := make([]objstore.Object, 0, len(e.objects))
		for _, obj := range e.objects {
			if r.Matches(obj.Key) {
				out = append(out, obj.Clone())
			}
		}
		objstore.SortObjects(out)
		return out
	}
	if len(keys) == 0 {
		return []objstore.Object{}
	}
	out := make([]objstore.Object, 0, len(keys))
	for k := range keys {
		if r.Matches(k) {
			if obj, ok := e.objects[k]; ok {
				out = append(out, obj.Clone())
			}
		}
	}
	objstore.SortObjects(out)
	return out
}

func (e *Engine) scanMetaLocked(r objstore.Range) []objstore.ObjectMeta {
	if r.Scope != "" && r.Kind != "" {
		names := e.byScopeKind[scopeKindKey{scope: r.Scope, kind: r.Kind}]
		if len(names) == 0 {
			return []objstore.ObjectMeta{}
		}
		start := 0
		if r.NamePrefix != "" {
			start, _ = slices.BinarySearch(names, r.NamePrefix)
		}
		out := make([]objstore.ObjectMeta, 0)
		for i := start; i < len(names); i++ {
			name := names[i]
			if r.NamePrefix != "" && !strings.HasPrefix(name, r.NamePrefix) {
				break
			}
			if obj, ok := e.objects[objstore.Key{Scope: r.Scope, Kind: r.Kind, Name: name}]; ok {
				out = append(out, obj.Meta())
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
	default:
		if len(e.objects) == 0 {
			return []objstore.ObjectMeta{}
		}
		out := make([]objstore.ObjectMeta, 0, len(e.objects))
		for _, obj := range e.objects {
			if r.Matches(obj.Key) {
				out = append(out, obj.Meta())
			}
		}
		objstore.SortObjectMeta(out)
		return out
	}
	if len(keys) == 0 {
		return []objstore.ObjectMeta{}
	}
	out := make([]objstore.ObjectMeta, 0, len(keys))
	for k := range keys {
		if r.Matches(k) {
			if obj, ok := e.objects[k]; ok {
				out = append(out, obj.Meta())
			}
		}
	}
	objstore.SortObjectMeta(out)
	return out
}
