package conformance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

// RunViewAndWatchConformance verifies multi-range View consistency and Watch
// event filtering including Range.NamePrefix.
func RunViewAndWatchConformance(t *testing.T, open func(*testing.T) objstore.Store) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	st := open(t)

	rApp := objstore.Range{Scope: "acme", Kind: "cfg", NamePrefix: "gw/"}
	rOther := objstore.Range{Scope: "acme", Kind: "other"}
	watchCh, err := st.Watch(ctx, rApp)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	rev, err := st.Apply(ctx, []objstore.Change{
		{Object: objstore.Object{Key: objstore.Key{Scope: "acme", Kind: "cfg", Name: "gw/r1"}, Data: []byte("1")}},
		{Object: objstore.Object{Key: objstore.Key{Scope: "acme", Kind: "cfg", Name: "svc/r2"}, Data: []byte("2")}},
		{Object: objstore.Object{Key: objstore.Key{Scope: "acme", Kind: "other", Name: "x"}, Data: []byte("3")}},
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}

	select {
	case batch := <-watchCh:
		if batch.Revision != rev || len(batch.Events) != 1 || batch.Events[0].Object.Key.Name != "gw/r1" || batch.Events[0].Type != objstore.EventPut {
			t.Fatalf("unexpected watch batch: %+v", batch)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Watch Put event")
	}

	view, err := st.View(ctx, []objstore.Range{rApp, rOther})
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	if view.Revision < rev || len(view.Objects[rApp]) != 1 || len(view.Objects[rOther]) != 1 {
		t.Fatalf("unexpected View: %+v", view)
	}

	if err := st.Delete(ctx, objstore.Key{Scope: "acme", Kind: "cfg", Name: "gw/r1"}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	select {
	case batch := <-watchCh:
		if len(batch.Events) != 1 || batch.Events[0].Type != objstore.EventDelete {
			t.Fatalf("unexpected delete batch: %+v", batch)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Watch Delete event")
	}

	// ResumeWatcher.WatchFrom delivers events committed after a View snapshot
	// without gaps and continues streaming subsequent mutations.
	if rw, ok := st.(objstore.ResumeWatcher); ok {
		if _, err := rw.WatchFrom(ctx, -1, rApp); !errors.Is(err, objstore.ErrInvalidRevision) {
			t.Fatalf("WatchFrom(-1) = %v, want ErrInvalidRevision", err)
		}
		snap, err := st.View(ctx, []objstore.Range{rApp})
		if err != nil {
			t.Fatalf("View before WatchFrom: %v", err)
		}
		kGap := objstore.Key{Scope: "acme", Kind: "cfg", Name: "gw/gap"}
		gapObj, err := st.Create(ctx, objstore.Object{Key: kGap, Data: []byte("gap-v1")})
		if err != nil {
			t.Fatalf("Create during watch gap: %v", err)
		}
		resumed, err := rw.WatchFrom(ctx, snap.Revision, rApp)
		if err != nil {
			t.Fatalf("WatchFrom: %v", err)
		}
		select {
		case batch, open := <-resumed:
			if !open || batch.Revision != gapObj.Revision || len(batch.Events) != 1 || batch.Events[0].Object.Key != kGap || string(batch.Events[0].Object.Data) != "gap-v1" {
				t.Fatalf("unexpected WatchFrom replay batch: open=%v batch=%+v", open, batch)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for WatchFrom replay batch")
		}
		kNext := objstore.Key{Scope: "acme", Kind: "cfg", Name: "gw/next"}
		nextObj, err := st.Create(ctx, objstore.Object{Key: kNext, Data: []byte("next-v1")})
		if err != nil {
			t.Fatalf("Create live after WatchFrom: %v", err)
		}
		select {
		case batch, open := <-resumed:
			if !open || batch.Revision != nextObj.Revision || len(batch.Events) != 1 || batch.Events[0].Object.Key != kNext {
				t.Fatalf("unexpected WatchFrom live batch: open=%v batch=%+v", open, batch)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for WatchFrom live batch")
		}
	}
}

// RunLeaseConformance verifies named LeaseStore acquisition/renewal/expiry/release
// and TTL-bound object leases (GrantLease, KeepAlive, RevokeLease, auto-expiry).
func RunLeaseConformance(t *testing.T, open func(*testing.T) Backend, opts Options) {
	t.Helper()
	ctx := t.Context()
	b := open(t)

	// Invalid lease requests fail closed across backends.
	if _, _, err := b.AcquireLease(ctx, objstore.LeaseRequest{Holder: "h1", TTL: time.Second}); !errors.Is(err, objstore.ErrInvalidLeaseRequest) {
		t.Fatalf("AcquireLease(empty name) = %v, want ErrInvalidLeaseRequest", err)
	}
	if _, _, err := b.AcquireLease(ctx, objstore.LeaseRequest{Name: "duty", TTL: time.Second}); !errors.Is(err, objstore.ErrInvalidLeaseRequest) {
		t.Fatalf("AcquireLease(empty holder) = %v, want ErrInvalidLeaseRequest", err)
	}
	if _, _, err := b.AcquireLease(ctx, objstore.LeaseRequest{Name: "duty", Holder: "h1", TTL: 0}); !errors.Is(err, objstore.ErrInvalidLeaseTTL) {
		t.Fatalf("AcquireLease(zero TTL) = %v, want ErrInvalidLeaseTTL", err)
	}

	t0 := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	l1, ok, err := b.AcquireLease(ctx, objstore.LeaseRequest{
		Name: "duty", Holder: "h1", Metadata: "m1", TTL: 10 * time.Second, Now: t0,
	})
	if err != nil || !ok || l1.Token <= 0 {
		t.Fatalf("AcquireLease h1 = (%+v, %v, %v)", l1, ok, err)
	}
	if got, ok, err := b.AcquireLease(ctx, objstore.LeaseRequest{
		Name: "duty", Holder: "h2", Metadata: "m2", TTL: 10 * time.Second, Now: t0.Add(5 * time.Second),
	}); err != nil || ok || got.Holder != "h1" {
		t.Fatalf("contended AcquireLease h2 = (%+v, %v, %v)", got, ok, err)
	}
	if !opts.ServerSideLeaseExpiry {
		l1r, ok, err := b.RenewLease(ctx, objstore.LeaseRequest{
			Name: "duty", Holder: "h1", Metadata: "m1-updated", Token: l1.Token, TTL: 10 * time.Second, Now: t0.Add(5 * time.Second),
		})
		if err != nil || !ok || l1r.Metadata != "m1-updated" {
			t.Fatalf("RenewLease h1 = (%+v, %v, %v)", l1r, ok, err)
		}
		if _, ok, err := b.RenewLease(ctx, objstore.LeaseRequest{
			Name: "duty", Holder: "h1", Token: l1.Token, TTL: 10 * time.Second, Now: t0.Add(20 * time.Second),
		}); err != nil || ok {
			t.Fatalf("expired RenewLease should fail: ok=%v err=%v", ok, err)
		}
		l2, ok, err := b.AcquireLease(ctx, objstore.LeaseRequest{
			Name: "duty", Holder: "h2", Metadata: "m2", TTL: 10 * time.Second, Now: t0.Add(20 * time.Second),
		})
		if err != nil || !ok || l2.Token <= l1.Token {
			t.Fatalf("reacquire h2 = (%+v, %v, %v)", l2, ok, err)
		}
		if err := b.ReleaseLease(ctx, objstore.LeaseRequest{Name: "duty", Holder: "h2", Token: l2.Token}); err != nil {
			t.Fatalf("ReleaseLease h2: %v", err)
		}
		if _, err := b.GetLease(ctx, "duty"); !errors.Is(err, objstore.ErrNotFound) {
			t.Fatalf("GetLease after release = %v, want ErrNotFound", err)
		}
	}

	if opts.ObjectLeaseTTL < 0 {
		return
	}
	ttl := opts.ObjectLeaseTTL
	if ttl == 0 {
		ttl = 60 * time.Millisecond
	}
	if _, err := b.GrantLease(ctx, 0); !errors.Is(err, objstore.ErrInvalidLeaseTTL) {
		t.Fatalf("GrantLease(0) = %v, want ErrInvalidLeaseTTL", err)
	}
	id, err := b.GrantLease(ctx, ttl)
	if err != nil || id <= 0 {
		t.Fatalf("GrantLease = (%d, %v)", id, err)
	}
	epKey := objstore.Key{Scope: "default", Kind: "ep", Name: "n1"}
	if _, err := b.CreateWithLease(ctx, objstore.Object{Key: epKey, Data: []byte("live")}, id); err != nil {
		t.Fatalf("CreateWithLease: %v", err)
	}
	if err := b.KeepAlive(ctx, id); err != nil {
		t.Fatalf("KeepAlive: %v", err)
	}
	if err := b.RevokeLease(ctx, id); err != nil {
		t.Fatalf("RevokeLease: %v", err)
	}
	if _, err := b.Get(ctx, epKey); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("Get after RevokeLease = %v, want ErrNotFound", err)
	}

	// Verify automatic TTL expiry removes bound objects.
	id2, err := b.GrantLease(ctx, ttl)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.PutWithLease(ctx, objstore.Object{Key: epKey, Data: []byte("ephemeral")}, id2); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(ttl*15 + time.Second)
	for {
		_, err := b.Get(ctx, epKey)
		if errors.Is(err, objstore.ErrNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("object lease did not expire; last err=%v", err)
		}
		time.Sleep(15 * time.Millisecond)
	}
}
