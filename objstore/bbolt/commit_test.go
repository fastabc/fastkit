package bbolt

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
	bolt "go.etcd.io/bbolt"
)

func newCommitStore(t *testing.T, opts Options) *Store {
	t.Helper()
	opts.LeaseSweepInterval = time.Hour
	st, err := Open(filepath.Join(t.TempDir(), "db"), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	return st
}

type gateContext struct {
	context.Context
	arrived chan struct{}
	once    sync.Once
}

func (c *gateContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.arrived) })
	return c.Context.Done()
}

func receive[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for event")
		var zero T
		return zero
	}
}

func TestCommitPublicationOrder(t *testing.T) {
	st := newCommitStore(t, Options{})
	ctx := t.Context()
	live, err := st.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	committed, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	errorsCh := make(chan error, 2)
	first := objstore.Object{Key: objstore.Key{Kind: "item", Name: "first"}}
	go func() {
		errorsCh <- st.commitObjects(ctx, nil, func(tx *bolt.Tx, p *publication) error {
			tx.OnCommit(func() { close(committed); <-release })
			return p.apply(tx, []objstore.Change{{Object: first}}, nil)
		})
	}()
	receive(t, committed)
	snap, err := st.View(ctx, []objstore.Range{{}})
	if err != nil || snap.Revision != 1 || len(snap.Objects[objstore.Range{}]) != 1 {
		t.Fatalf("view at commit: %+v %v", snap, err)
	}
	resumed, err := st.WatchFrom(ctx, snap.Revision)
	if err != nil {
		t.Fatal(err)
	}
	second := &gateContext{Context: ctx, arrived: make(chan struct{})}
	go func() {
		_, err := st.Put(second, objstore.Object{Key: objstore.Key{Kind: "item", Name: "second"}})
		errorsCh <- err
	}()
	receive(t, second.arrived)
	// A canceled writer must be able to leave while the first is still paused.
	waiting, cancel := context.WithCancel(ctx)
	blocked := &gateContext{Context: waiting, arrived: make(chan struct{})}
	canceled := make(chan error, 1)
	go func() { canceled <- st.Delete(blocked, first.Key) }()
	receive(t, blocked.arrived)
	cancel()
	if err := receive(t, canceled); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	unblock()
	for range 2 {
		if err := receive(t, errorsCh); err != nil {
			t.Fatal(err)
		}
	}
	replay, err := st.WatchFrom(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range []<-chan objstore.RevisionBatch{live, replay, resumed} {
		for i, name := range []string{"first", "second"} {
			if ch == resumed && i == 0 {
				continue
			}
			b := receive(t, ch)
			if b.Revision != int64(i+1) || len(b.Events) != 1 || b.Events[0].Object.Key.Name != name {
				t.Fatalf("want %s, got %+v", name, b)
			}
		}
	}
}

func TestSweepRollbackAndPublish(t *testing.T) {
	now := time.Now().UTC()
	st := newCommitStore(t, Options{Now: func() time.Time { return now }})
	ctx := t.Context()
	id, err := st.GrantLease(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	key := objstore.Key{Kind: "item", Name: "a"}
	if _, err := st.PutWithLease(ctx, objstore.Object{Key: key}, id); err != nil {
		t.Fatal(err)
	}
	ch, err := st.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if _, err := st.PutWithLease(ctx, objstore.Object{Key: key}, id); !errors.Is(err, objstore.ErrLeaseNotFound) {
		t.Fatal(err)
	}
	if len(ch) != 0 {
		t.Fatal("published rolled back sweep")
	}
	if _, err := st.Put(ctx, objstore.Object{Key: key}); err != nil {
		t.Fatal(err)
	}
	for i, typ := range []objstore.EventType{objstore.EventDelete, objstore.EventPut} {
		b := receive(t, ch)
		if b.Revision != int64(2+i) || len(b.Events) != 1 || b.Events[0].Type != typ {
			t.Fatal(b)
		}
	}
	l, ok, err := st.AcquireLease(ctx, objstore.LeaseRequest{Name: "n", Holder: "h", TTL: time.Minute})
	if !ok || err != nil || l.Token != 4 {
		t.Fatal(l, err)
	}
	if err := st.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if b := receive(t, ch); b.Revision != 5 {
		t.Fatal(b)
	}
}

func TestConcurrentPublication(t *testing.T) {
	const workers, each = 8, 20
	st := newCommitStore(t, Options{NoSync: true, WatchBuffer: workers * each})
	ch, err := st.Watch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			for range each {
				if _, err := st.Put(t.Context(), objstore.Object{Key: objstore.Key{Kind: "item", Name: fmt.Sprint(i)}}); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	for i := range workers * each {
		if b := receive(t, ch); b.Revision != int64(i+1) {
			t.Fatal(i, b.Revision)
		}
	}
}

func TestExpiryHint(t *testing.T) {
	now := time.Now().UTC()
	opts := Options{Now: func() time.Time { return now }, LeaseSweepInterval: time.Hour, NoSync: true}
	st := newCommitStore(t, opts)
	ctx := t.Context()
	grant := func(ttl time.Duration) objstore.LeaseID {
		id, err := st.GrantLease(ctx, ttl)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	for range 100 {
		grant(time.Hour)
	}
	scans := func(want int) {
		t.Helper()
		err := st.commit(ctx, func(tx *bolt.Tx, p *publication) error {
			n := 0
			ids, err := p.scanExpired(tx, func(raw []byte) (time.Duration, time.Time, error) { n++; return decodeObjLease(raw) })
			if len(ids) != 0 || n != want {
				t.Fatalf("decoded %d want %d, expired %v", n, want, ids)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	scans(100)
	scans(0)
	id := grant(2 * time.Second)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	st, err = Open(st.Dir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	scans(101)
	now = now.Add(time.Second)
	if err := st.KeepAlive(ctx, id); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	scans(101)
	if err := st.RevokeLease(ctx, id); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		key := objstore.Key{Kind: "item", Name: fmt.Sprint(i)}
		if _, err := st.PutWithLease(ctx, objstore.Object{Key: key}, grant(time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
	ch, err := st.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Millisecond)
	st.sweepOnce()
	if b := receive(t, ch); len(b.Events) != 3 || b.Revision != 4 {
		t.Fatalf("expiry group: %+v", b)
	}
	scans(0)
}
