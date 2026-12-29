package bbolt

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

type countedContext struct {
	context.Context
	done <-chan struct{}
	regs atomic.Int64
}

func (c *countedContext) Value(any) any { return nil }

func (c *countedContext) Done() <-chan struct{} { return c.done }

func (c *countedContext) AfterFunc(fn func()) func() bool {
	c.regs.Add(1)
	stop := context.AfterFunc(c.Context, func() {
		c.regs.Add(-1)
		fn()
	})
	return func() bool {
		if !stop() {
			return false
		}
		c.regs.Add(-1)
		return true
	}
}

func TestWatcherLifetime(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &countedContext{Context: parent, done: parent.Done()}
	st := newCommitStore(t, Options{WatchBuffer: 1})
	for range 32 {
		if _, err := st.Watch(c); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if _, err := st.Put(t.Context(), objstore.Object{Key: objstore.Key{Kind: "item", Name: "a"}}); err != nil {
			t.Fatal(err)
		}
	}
	if c.regs.Load() != 0 {
		t.Fatal("slow subscribers retained")
	}
	if _, err := st.Watch(c); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if n := c.regs.Load(); n != 0 {
		t.Fatalf("after store close: %d registrations want 0", n)
	}
}

func TestWatchBoundsAndIsolation(t *testing.T) {
	ctx := t.Context()
	h := newWatchHub(0, 3, 2)
	defer h.close()
	ranges := []objstore.Range{{Kind: "a"}, {Kind: "b"}}
	live, err := h.watchFrom(ctx, 2, ranges)
	if err != nil {
		t.Fatal(err)
	}
	ranges[0].Kind = "mutated"
	for i := int64(1); i <= 10; i++ {
		h.publish(objstore.RevisionBatch{Revision: i, Events: []objstore.Event{{Object: objstore.Object{Key: objstore.Key{Kind: "a", Name: "k"}, Data: []byte("v")}}}}, nil)
		if i > 2 {
			b := receive(t, live)
			if b.Revision != i || len(b.Events) != 1 {
				t.Fatal(i, b)
			}
			b.Events[0].Object.Data[0] = 'x'
		}
	}
	for _, after := range []int64{6, 7, 8} {
		ch, err := h.watchFrom(ctx, after, nil)
		if err != nil {
			t.Fatal(err)
		}
		if after < 8 {
			select {
			case _, ok := <-ch:
				if ok {
					t.Fatal("partial replay")
				}
			default:
				t.Fatal("expected closed stream")
			}
			continue
		}
		for _, rev := range []int64{9, 10} {
			b := receive(t, ch)
			if b.Revision != rev || string(b.Events[0].Object.Data) != "v" {
				t.Fatal(b)
			}
		}
	}
}

func TestWatchCancelClose(t *testing.T) {
	for range 16 {
		h := newWatchHub(0, 1, 1)
		ctx, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		wg.Go(cancel)
		wg.Go(h.close)
		ch, err := h.watch(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		select {
		case _, ok := <-ch:
			if ok {
				t.Fatal("unexpected event")
			}
		case <-time.After(time.Second):
			t.Fatal("not closed")
		}
	}
}

func TestReadOnlyAssertions(t *testing.T) {
	ctx := t.Context()
	st := newCommitStore(t, Options{})
	key := objstore.Key{Kind: "item", Name: "a"}
	absent := objstore.Key{Kind: "item", Name: "missing"}
	obj, err := st.Create(ctx, objstore.Object{Key: key})
	if err != nil {
		t.Fatal(err)
	}
	leased := objstore.Key{Kind: "item", Name: "ttl"}
	id, err := st.GrantLease(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	bound, err := st.CreateWithLease(ctx, objstore.Object{Key: leased}, id)
	if err != nil {
		t.Fatal(err)
	}
	check := func(k objstore.Key, v int64) objstore.Change {
		return objstore.Change{Object: objstore.Object{Key: k, Revision: v}, CheckOnly: true}
	}
	verify := func(ro objstore.Store) {
		t.Helper()
		for _, tc := range []struct {
			changes []objstore.Change
			want    int64
			err     error
		}{
			{nil, 0, nil},
			{[]objstore.Change{check(key, obj.Revision), check(absent, 0), check(leased, bound.Revision)}, bound.Revision, nil},
			{[]objstore.Change{check(key, 2)}, 0, objstore.ErrConflict},
			{[]objstore.Change{check(key, obj.Revision), check(absent, 1)}, 0, objstore.ErrConflict},
			{[]objstore.Change{check(key, obj.Revision), {Object: objstore.Object{Key: absent}}}, 0, objstore.ErrReadOnly},
		} {
			got, err := ro.Apply(ctx, tc.changes)
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("got %d, %v want %d, %v", got, err, tc.want, tc.err)
			}
		}
	}
	verify(objstore.NewReadOnly(st))
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(st.Dir(), ReadOnlyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	verify(ro)
	ro.inner.nowFn = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if rev, err := ro.Apply(ctx, []objstore.Change{check(leased, 0)}); rev != bound.Revision || err != nil {
		t.Fatal(rev, err)
	}
	if _, err := ro.Get(ctx, leased); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatal(err)
	}
}
