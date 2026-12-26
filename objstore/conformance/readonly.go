package conformance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

// RunReadOnlyConformance verifies objstore.NewReadOnly, IsReadOnly,
// pure-CheckOnly Apply, read-only LeaseStore isolation, and Fenced wrapper
// capability preservation across any backend.
func RunReadOnlyConformance(t *testing.T, open func(*testing.T) Backend) {
	t.Helper()
	ctx := t.Context()
	base := open(t)

	key := objstore.Key{Scope: "ro", Kind: "cfg", Name: "alpha"}
	created, err := base.Create(ctx, objstore.Object{Key: key, Data: []byte("v1")})
	if err != nil {
		t.Fatalf("seed Create: %v", err)
	}
	if _, acquired, err := base.AcquireLease(ctx, objstore.LeaseRequest{
		Name: "leader", Holder: "node-a", TTL: 5 * time.Second,
	}); err != nil || !acquired {
		t.Fatalf("seed AcquireLease = (%v, %v)", acquired, err)
	}

	ro := objstore.NewReadOnly(base)
	if !objstore.IsReadOnly(ro) {
		t.Fatalf("IsReadOnly(ro) = false, want true")
	}
	if objstore.IsReadOnly(base) {
		t.Fatalf("IsReadOnly(base) = true, want false")
	}
	if objstore.MaxTransactionChanges(ro) != objstore.MaxTransactionChanges(base) {
		t.Fatalf("MaxTransactionChanges mismatch: ro=%d base=%d", objstore.MaxTransactionChanges(ro), objstore.MaxTransactionChanges(base))
	}
	if objstore.SupportsResumeWatch(ro) != objstore.SupportsResumeWatch(base) {
		t.Fatalf("SupportsResumeWatch mismatch: ro=%v base=%v", objstore.SupportsResumeWatch(ro), objstore.SupportsResumeWatch(base))
	}

	// Read paths succeed.
	got, err := ro.Get(ctx, key)
	if err != nil || string(got.Data) != "v1" {
		t.Fatalf("ro.Get = (%q, %v)", got.Data, err)
	}
	if metas, err := objstore.ListMeta(ctx, ro, objstore.Range{Scope: "ro", Kind: "cfg"}); err != nil || len(metas) != 1 {
		t.Fatalf("ro.ListMeta = (%d, %v)", len(metas), err)
	}
	if v, err := ro.View(ctx, []objstore.Range{{Scope: "ro", Kind: "cfg"}}); err != nil || len(v.Objects[objstore.Range{Scope: "ro", Kind: "cfg"}]) != 1 {
		t.Fatalf("ro.View = (%+v, %v)", v, err)
	}

	// Pure CheckOnly Apply succeeds on matching revision and conflicts on stale revision.
	if _, err := ro.Apply(ctx, []objstore.Change{
		{Object: objstore.Object{Key: key, Revision: created.Revision}, CheckOnly: true},
	}); err != nil {
		t.Fatalf("ro.Apply(CheckOnly matching) = %v, want nil", err)
	}
	if _, err := ro.Apply(ctx, []objstore.Change{
		{Object: objstore.Object{Key: key, Revision: created.Revision + 1}, CheckOnly: true},
	}); !errors.Is(err, objstore.ErrConflict) {
		t.Fatalf("ro.Apply(CheckOnly stale) = %v, want ErrConflict", err)
	}

	// Every mutating Store call fails closed with ErrReadOnly.
	assertReadOnlyErr(t, "Put", func() error { _, err := ro.Put(ctx, created); return err })
	assertReadOnlyErr(t, "Create", func() error {
		_, err := ro.Create(ctx, objstore.Object{Key: objstore.Key{Scope: "ro", Kind: "cfg", Name: "beta"}, Data: []byte("x")})
		return err
	})
	assertReadOnlyErr(t, "Delete", func() error { return ro.Delete(ctx, key) })
	assertReadOnlyErr(t, "DeleteIfRevision", func() error { return ro.DeleteIfRevision(ctx, key, created.Revision) })
	assertReadOnlyErr(t, "DeleteBatch", func() error { _, err := ro.DeleteBatch(ctx, []objstore.Key{key}); return err })
	assertReadOnlyErr(t, "Apply(Put)", func() error {
		_, err := ro.Apply(ctx, []objstore.Change{{Object: objstore.Object{Key: key, Revision: created.Revision, Data: []byte("v2")}}})
		return err
	})
	assertReadOnlyErr(t, "GrantLease", func() error { _, err := ro.GrantLease(ctx, time.Second); return err })
	assertReadOnlyErr(t, "KeepAlive", func() error { return ro.KeepAlive(ctx, 1) })
	assertReadOnlyErr(t, "RevokeLease", func() error { return ro.RevokeLease(ctx, 1) })
	assertReadOnlyErr(t, "PutWithLease", func() error { _, err := ro.PutWithLease(ctx, created, 1); return err })
	assertReadOnlyErr(t, "CreateWithLease", func() error { _, err := ro.CreateWithLease(ctx, created, 1); return err })
	assertReadOnlyErr(t, "Fenced.Put", func() error {
		_, err := ro.Fenced(objstore.StaticFence("leader", "node-a", 1)).Put(ctx, created)
		return err
	})

	// LeaseStoreOf through ReadOnly permits GetLease but blocks lease mutations.
	ls, ok := objstore.LeaseStoreOf(ro)
	if !ok {
		t.Fatalf("LeaseStoreOf(ro) = false, want true")
	}
	lease, err := ls.GetLease(ctx, "leader")
	if err != nil || lease.Holder != "node-a" {
		t.Fatalf("ro LeaseStore.GetLease = (%+v, %v)", lease, err)
	}
	assertReadOnlyErr(t, "LeaseStore.AcquireLease", func() error {
		_, _, err := ls.AcquireLease(ctx, objstore.LeaseRequest{Name: "leader", Holder: "node-b", TTL: time.Second})
		return err
	})
	assertReadOnlyErr(t, "LeaseStore.RenewLease", func() error {
		_, _, err := ls.RenewLease(ctx, objstore.LeaseRequest{Name: "leader", Holder: "node-a", Token: lease.Token, TTL: time.Second})
		return err
	})
	assertReadOnlyErr(t, "LeaseStore.ReleaseLease", func() error {
		return ls.ReleaseLease(ctx, objstore.LeaseRequest{Name: "leader", Holder: "node-a", Token: lease.Token})
	})

	// Fenced wrapper preserves Unwrapper, MaxTransactionChanges, and SupportsResumeWatch.
	fenced := base.Fenced(objstore.StaticFence("leader", "node-a", lease.Token))
	if _, ok := fenced.(objstore.Unwrapper); !ok {
		t.Fatalf("fenced store does not implement Unwrapper")
	}
	if objstore.MaxTransactionChanges(fenced) != objstore.MaxTransactionChanges(base) {
		t.Fatalf("fenced MaxTransactionChanges mismatch")
	}
	if objstore.SupportsResumeWatch(fenced) != objstore.SupportsResumeWatch(base) {
		t.Fatalf("fenced SupportsResumeWatch mismatch")
	}

	// Follow delivers baseline View and live updates through ro store.
	followCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	gotReset := make(chan int64, 1)
	gotBatch := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- objstore.Follow(followCtx, ro, objstore.FollowOptions{
			Ranges:      []objstore.Range{{Scope: "ro", Kind: "cfg"}},
			BackoffBase: 5 * time.Millisecond,
			OnReset: func(_ context.Context, v objstore.View) error {
				select {
				case gotReset <- v.Revision:
				default:
				}
				return nil
			},
			OnBatch: func(_ context.Context, b objstore.RevisionBatch) error {
				for _, ev := range b.Events {
					if ev.Object.Key == key {
						select {
						case gotBatch <- string(ev.Object.Data):
						default:
						}
					}
				}
				return nil
			},
		})
	}()
	select {
	case <-gotReset:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Follow OnReset")
	}
	created.Data = []byte("v2")
	if _, err := base.Put(ctx, created); err != nil {
		t.Fatalf("base.Put v2: %v", err)
	}
	select {
	case v := <-gotBatch:
		if v != "v2" {
			t.Fatalf("Follow batch value = %q, want v2", v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Follow OnBatch")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Follow exit = %v, want context.Canceled", err)
	}
}

func assertReadOnlyErr(t *testing.T, name string, fn func() error) {
	t.Helper()
	if err := fn(); !errors.Is(err, objstore.ErrReadOnly) {
		t.Fatalf("%s = %v, want ErrReadOnly", name, err)
	}
}
