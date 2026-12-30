package etcd_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/etcd"
	"github.com/fastabc/fastkit/objstore/etcd/etcdtest"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// v0.3.7 allows Store values to be map keys.
var _ map[etcd.Store]struct{}

func TestBorrowedStoresHaveIndependentLifetimes(t *testing.T) {
	cluster := etcdtest.StartSingle(t)
	owner := cluster.OpenStore(t, t.Context(), "/owner")
	a, b := etcd.NewBorrowed(owner.Client(), "/a"), etcd.NewBorrowed(owner.Client(), "/b")
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	ch, err := a.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("watch should close")
		}
	case <-ctx.Done():
		t.Fatal("borrowed watch still live")
	}
	key := objstore.Key{Kind: "k", Name: "n"}
	if _, err = a.Get(ctx, key); !errors.Is(err, context.Canceled) {
		t.Fatalf("closed borrowed wrapper Get: %v", err)
	}
	if _, err = b.Put(ctx, objstore.Object{Key: key}); err != nil {
		t.Fatal("peer closed", err)
	}
	if err = b.Close(); err != nil || owner.Client().Ctx().Err() != nil {
		t.Fatal("shared client closed", err)
	}
	if err = owner.Close(); err != nil || owner.Client().Ctx().Err() == nil {
		t.Fatal("owned client still active", err)
	}
}

// The physical key order starts with kind and uses URL escaping; a server
// LIMIT alone would miss logical winners in the final page.
func TestLimitedViewAcrossRealEtcdPages(t *testing.T) {
	c := etcdtest.StartSingle(t)
	ctx := t.Context()
	s := c.OpenStore(t, ctx, "/ranges")
	batch := make([]objstore.Change, 0, 50)
	for i := range 150 {
		scope := "z"
		kind := "a"
		if i >= 140 {
			scope = "a"
			kind = "z"
		}
		obj := objstore.Object{Key: objstore.Key{Kind: kind, Scope: scope, Name: fmt.Sprintf("key/%03d", i)}, Data: []byte("payload")}
		batch = append(batch, objstore.Change{Object: obj})
		if len(batch) == 50 {
			if _, err := s.Apply(ctx, batch); err != nil {
				t.Fatal(err)
			}
			batch = batch[:0]
		}
	}
	full, err := s.List(ctx, objstore.Range{})
	if err != nil || len(full) != 150 {
		t.Fatal(len(full), err)
	}
	q := objstore.Range{Limit: 3}
	projection := objstore.Range{Limit: 1, KeysOnly: true}
	// A later page physically contains the eventual first logical result. Write
	// a different value after page one arrives: a consistent view must still
	// return the old revision and value. The recorder counts actual KV payload
	// bytes returned by etcd, excluding gRPC framing/metadata.
	before := full[0]
	kv := &rangeReadMeter{KV: s.Client().KV}
	s.Client().KV = kv
	defer func() { s.Client().KV = kv.KV }()
	kv.onFirst = func() {
		if _, err := s.Put(ctx, objstore.Object{Key: before.Key, Data: []byte("changed after first page")}); err != nil {
			t.Fatal(err)
		}
	}
	view, err := s.View(ctx, []objstore.Range{q, projection})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(view.Objects[q], full[:3], func(a, b objstore.Object) bool {
		return a.Key == b.Key && a.Revision == b.Revision && string(a.Data) == string(b.Data)
	}) {
		t.Fatal("view top-3 differs from full query")
	}
	keys := view.Objects[projection]
	if len(keys) != 1 || len(keys[0].Data) != 0 || keys[0].Key != full[0].Key || keys[0].Revision != full[0].Revision || keys[0].Key.Scope != "a" {
		t.Fatal("bad projected logical first key", keys)
	}
	if kv.calls != 2 || kv.keyBytes == 0 || kv.valueBytes == 0 {
		t.Fatalf("mixed request: calls=%d key=%d value=%d", kv.calls, kv.keyBytes, kv.valueBytes)
	}
	t.Logf("mixed projection: pages=%d, key bytes=%d, value bytes=%d", kv.calls, kv.keyBytes, kv.valueBytes)
	kv.calls, kv.keyBytes, kv.valueBytes = 0, 0, 0
	now, err := s.List(ctx, projection)
	if err != nil || len(now) != 1 || now[0].Revision <= view.Revision || now[0].Key != before.Key {
		t.Fatalf("latest independent query: %v %v", now, err)
	}
	if kv.calls != 2 || kv.keyBytes == 0 || kv.valueBytes != 0 {
		t.Fatalf("keys-only request: calls=%d key=%d value=%d", kv.calls, kv.keyBytes, kv.valueBytes)
	}
	t.Logf("keys-only projection: pages=%d, key bytes=%d, value bytes=%d", kv.calls, kv.keyBytes, kv.valueBytes)
}

type rangeReadMeter struct {
	clientv3.KV
	calls, keyBytes, valueBytes int
	onFirst                     func()
}

func (m *rangeReadMeter) Get(ctx context.Context, key string, opts ...clientv3.OpOption) (*clientv3.GetResponse, error) {
	res, err := m.KV.Get(ctx, key, opts...)
	if err != nil {
		return nil, err
	}
	m.calls++
	for _, kv := range res.Kvs {
		m.keyBytes += len(kv.Key)
		m.valueBytes += len(kv.Value)
	}
	if fn := m.onFirst; fn != nil {
		m.onFirst = nil
		fn()
	}
	return res, nil
}

func TestBorrowedFenceSourceObservesCloseWithoutRPC(t *testing.T) {
	// A cooperative source must observe store closure even when it has not
	// yet issued an RPC. An injected zero client is sufficient: no network.
	s := etcd.NewBorrowed(&clientv3.Client{}, "/fixture")
	defer func() { _ = s.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	entered := make(chan struct{})
	fenced := s.Fenced(func(ctx context.Context) objstore.FenceToken {
		close(entered)
		<-ctx.Done()
		return objstore.FenceToken{}
	})
	result := make(chan error, 1)
	go func() {
		_, err := fenced.Put(ctx, objstore.Object{Key: objstore.Key{Kind: "k", Name: "n"}})
		result <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("source never entered")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) || ctx.Err() != nil {
			t.Fatalf("source did not observe wrapper Close: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("cooperative source remained blocked after wrapper Close")
	}
	// A subsequent call must fail before invoking the source again.
	if _, err := fenced.Put(t.Context(), objstore.Object{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("closed wrapper: %v", err)
	}
}
