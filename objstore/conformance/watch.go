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
		t.Run("FutureLowerBound", func(t *testing.T) {
			// The next write may skip revisions (for example on a shared etcd).
			after := nextObj.Revision + 1
			stream, err := rw.WatchFrom(ctx, after, rApp, rOther)
			if err != nil {
				t.Fatal(err)
			}
			var saved objstore.Object
			for range 2 {
				saved, err = st.Put(ctx, objstore.Object{Key: kNext})
				if err != nil {
					t.Fatal(err)
				}
				if saved.Revision > after {
					break
				}
			}
			select {
			case batch, ok := <-stream:
				if !ok || batch.Revision <= after || batch.Revision != saved.Revision {
					t.Fatalf("after %d got %d, want %d", after, batch.Revision, saved.Revision)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting past lower bound")
			}
		})
	}
}
