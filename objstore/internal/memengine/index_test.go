package memengine

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"testing"

	"github.com/fastabc/fastkit/objstore"
)

func TestLimitedProjection(t *testing.T) {
	e := New(Options{})
	defer func() { _ = e.Close(nil) }()
	ctx := t.Context()
	var all []objstore.Object
	for _, i := range rand.New(rand.NewPCG(1, 2)).Perm(2400) {
		k := objstore.Key{Scope: fmt.Sprint(i % 3), Kind: fmt.Sprint(i / 3 % 2), Name: fmt.Sprintf("%04d", i/6)}
		o, err := e.Put(ctx, objstore.Object{Key: k, Labels: map[string]string{"a": "b"}, Data: []byte("abc")})
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, o)
	}
	objstore.SortObjects(all)
	for _, r := range []objstore.Range{{}, {Kind: "0"}, {Scope: "2"}, {NamePrefix: "039"}, {Scope: "1", Kind: "0", NamePrefix: "01"}, {NamePrefix: "missing"}} {
		for _, limit := range []int{1, 10, 1000, 0, 2500} {
			for _, keysOnly := range []bool{false, true} {
				r.Limit, r.KeysOnly = limit, keysOnly
				want := []objstore.Object{}
				meta := []objstore.ObjectMeta{}
				for _, o := range all {
					if !r.Matches(o.Key) {
						continue
					}
					if keysOnly {
						o = objstore.Object{Key: o.Key, Revision: o.Revision}
					}
					want = append(want, o)
					meta = append(meta, o.Meta())
					if len(want) == limit {
						break
					}
				}
				got, err := e.List(ctx, r)
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("List %+v: %v, len=%d want=%d", r, err, len(got), len(want))
				}
				if !keysOnly && len(got) > 0 {
					got[0].Labels["a"] = "changed"
					got[0].Data[0] = 'x'
				}
				m, err := e.ListMeta(ctx, r)
				if err != nil || !reflect.DeepEqual(m, meta) {
					t.Fatalf("ListMeta %+v: %v", r, err)
				}
				view, err := e.View(ctx, []objstore.Range{r})
				if err != nil || !reflect.DeepEqual(view.Objects[r], want) {
					t.Fatalf("View %+v: %v", r, err)
				}
			}
		}
	}
}

func BenchmarkWideLimit(b *testing.B) {
	e := New(Options{})
	defer func() { _ = e.Close(nil) }()
	for i := range 10000 {
		k := objstore.Key{Scope: "s", Kind: "k", Name: fmt.Sprintf("%05d", i)}
		if _, err := e.Put(b.Context(), objstore.Object{Key: k, Data: []byte("v")}); err != nil {
			b.Fatal(err)
		}
	}
	for _, limit := range []int{1, 10, 1000, 5000, 10000} {
		for _, r := range []objstore.Range{{}, {Kind: "k"}, {Kind: "k", Scope: "s"}} {
			if limit != 10 && r.Kind != "" {
				continue
			}
			r.Limit = limit
			r.KeysOnly = true
			b.Run(fmt.Sprintf("limit%d/%s%s", limit, r.Scope, r.Kind), func(b *testing.B) {
				last := fmt.Sprintf("%05d", limit-1)
				for b.Loop() {
					v, err := e.List(b.Context(), r)
					if err != nil || len(v) != limit || v[limit-1].Key.Name != last {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
