package etcd

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/fastabc/fastkit/objstore"
	"go.etcd.io/etcd/api/v3/etcdserverpb"
	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type pagingKV struct {
	clientv3.KV
	t     *testing.T
	calls int
}

func (p *pagingKV) Get(_ context.Context, k string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	op := clientv3.OpGet(k, opts...)
	if n := op.Limit(); n != scanPageSize {
		p.t.Fatalf("page size %d", n)
	}
	if !op.IsKeysOnly() {
		p.t.Fatal("KeysOnly projection not pushed down")
	}
	prefix := "/p/objects/"
	if string(op.RangeBytes()) != clientv3.GetPrefixRangeEnd(prefix) {
		p.t.Fatal("changed range end")
	}
	p.calls++
	out := &clientv3.GetResponse{Header: &etcdserverpb.ResponseHeader{Revision: 41}}
	if p.calls == 1 {
		if k != prefix || op.Rev() != 0 {
			p.t.Fatal("bad first page", k, op.Rev())
		}
		for i := range scanPageSize {
			out.Kvs = append(out.Kvs, &mvccpb.KeyValue{Key: []byte(fmt.Sprintf("%sk/z/n%03d", prefix, i)), ModRevision: 40})
		}
		out.More = true
	} else {
		if p.calls != 2 || op.Rev() != 41 || k != prefix+"k/z/n127\x00" {
			p.t.Fatal("bad continuation", p.calls, k, op.Rev())
		}
		// In physical order zz comes after k. Logical ordering starts with scope.
		out.Header.Revision = 73 // current revision may advance but this Get is at 41.
		out.Kvs = []*mvccpb.KeyValue{{Key: []byte(prefix + "zz/a/n%2F0"), ModRevision: 39}}
	}
	return out, nil
}

func TestRangePagesPinRevisionAndKeepFirstLogicalKeys(t *testing.T) {
	for _, mode := range []string{"list", "view", "meta"} {
		kv := &pagingKV{t: t}
		st := New(&clientv3.Client{KV: kv}, "/p")
		r := objstore.Range{Limit: 1, KeysOnly: true}
		var key objstore.Key
		var rev int64
		switch mode {
		case "list":
			v, err := st.List(t.Context(), r)
			if err != nil || len(v) != 1 || cap(v) != 1 {
				t.Fatal(mode, v, err)
			}
			key, rev = v[0].Key, v[0].Revision
		case "view":
			v, err := st.View(t.Context(), []objstore.Range{r, r})
			if err != nil || v.Revision != 41 || len(v.Objects[r]) != 1 || cap(v.Objects[r]) != 1 {
				t.Fatal(mode, v, err)
			}
			key, rev = v.Objects[r][0].Key, v.Objects[r][0].Revision
		case "meta":
			v, err := st.ListMeta(t.Context(), r)
			if err != nil || len(v) != 1 || cap(v) != 1 {
				t.Fatal(mode, v, err)
			}
			key, rev = v[0].Key, v[0].Revision
		}
		if kv.calls != 2 || key.Scope != "a" || key.Name != "n/0" || rev != 39 {
			t.Fatal(mode, kv.calls, key, rev)
		}
	}
}

func BenchmarkDecodedRangeLimit(b *testing.B) {
	rows := make([]objstore.Object, 10000)
	for i := range rows {
		rows[i].Key = objstore.Key{Scope: fmt.Sprintf("s%02d", i%53), Kind: "k", Name: fmt.Sprint(i)}
	}
	for _, k := range []int{1, 100} {
		b.Run(fmt.Sprintf("sort-all/%d", k), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				all := slices.Clone(rows)
				objstore.SortObjects(all)
				if len(all[:k]) != k {
					b.Fatal(k)
				}
			}
		})
		b.Run(fmt.Sprintf("bounded/%d", k), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				x := newTop(k, func(o objstore.Object) objstore.Key { return o.Key })
				for _, o := range rows {
					x.add(o)
				}
				if len(x.sorted()) != k {
					b.Fatal(k)
				}
			}
		})
	}
}
