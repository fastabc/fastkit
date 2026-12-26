package conformance

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

// RunObjectsConformance verifies CRUD, CAS, DeleteBatch, Scope normalization,
// Range.NamePrefix filtering, clone isolation, and ListMeta.
func RunObjectsConformance(t *testing.T, open func(*testing.T) objstore.Store) {
	t.Helper()
	ctx := t.Context()
	st := open(t)

	// Invalid keys (empty Kind/Name or control characters) fail closed.
	for _, badKey := range []objstore.Key{
		{Scope: "default", Kind: "", Name: "x"},
		{Scope: "default", Kind: "cfg", Name: ""},
		{Scope: "default", Kind: "cfg\x00", Name: "x"},
		{Scope: "default", Kind: "cfg", Name: "bad\nname"},
	} {
		if _, err := st.Create(ctx, objstore.Object{Key: badKey, Data: []byte("x")}); !errors.Is(err, objstore.ErrInvalidKey) {
			t.Fatalf("Create(%+v) = %v, want ErrInvalidKey", badKey, err)
		}
		if _, err := st.Get(ctx, badKey); !errors.Is(err, objstore.ErrInvalidKey) {
			t.Fatalf("Get(%+v) = %v, want ErrInvalidKey", badKey, err)
		}
	}

	k1 := objstore.Key{Kind: "cfg", Name: "app/alpha"}
	created, err := st.Create(ctx, objstore.Object{
		Key:    k1,
		Data:   []byte(`{"v":1}`),
		Labels: map[string]string{"env": "prod"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.Key.Scope != objstore.DefaultScope || created.Revision <= 0 {
		t.Fatalf("unexpected created object: %+v", created)
	}
	if _, err := st.Create(ctx, objstore.Object{Key: k1, Data: []byte(`{"v":2}`)}); !errors.Is(err, objstore.ErrConflict) {
		t.Fatalf("duplicate Create = %v, want ErrConflict", err)
	}

	// Mutating returned Data/Labels must not corrupt stored state.
	created.Data[0] = 'X'
	created.Labels["env"] = "mutated"
	got, err := st.Get(ctx, k1)
	if err != nil || !bytes.Equal(got.Data, []byte(`{"v":1}`)) || got.Labels["env"] != "prod" {
		t.Fatalf("clone isolation failed: got=%+v err=%v", got, err)
	}

	// CAS Put rejects stale revision and advances revision on match.
	stale := got
	stale.Revision = got.Revision + 99
	if _, err := st.Put(ctx, stale); !errors.Is(err, objstore.ErrConflict) {
		t.Fatalf("stale Put = %v, want ErrConflict", err)
	}
	got.Data = []byte(`{"v":2}`)
	updated, err := st.Put(ctx, got)
	if err != nil || updated.Revision <= got.Revision {
		t.Fatalf("CAS Put = (%+v, %v)", updated, err)
	}

	// Seed multiple keys across scopes/prefixes to test List & ListMeta.
	for _, obj := range []objstore.Object{
		{Key: objstore.Key{Scope: "default", Kind: "cfg", Name: "app/beta"}, Data: []byte("b")},
		{Key: objstore.Key{Scope: "default", Kind: "cfg", Name: "other/gamma"}, Data: []byte("g")},
		{Key: objstore.Key{Scope: "tenant2", Kind: "cfg", Name: "app/delta"}, Data: []byte("d")},
	} {
		if _, err := st.Create(ctx, obj); err != nil {
			t.Fatalf("seed %+v: %v", obj.Key, err)
		}
	}

	prefixed, err := st.List(ctx, objstore.Range{Scope: "default", Kind: "cfg", NamePrefix: "app/"})
	if err != nil || len(prefixed) != 2 || prefixed[0].Key.Name != "app/alpha" || prefixed[1].Key.Name != "app/beta" {
		t.Fatalf("List(NamePrefix) = (%+v, %v)", prefixed, err)
	}
	metas, err := objstore.ListMeta(ctx, st, objstore.Range{Scope: "default", Kind: "cfg", NamePrefix: "app/"})
	if err != nil || len(metas) != 2 || metas[0].Key != updated.Key || metas[0].Revision != updated.Revision {
		t.Fatalf("ListMeta = (%+v, %v)", metas, err)
	}

	// Projection and limit must be backend independent even when escaped
	// storage key ordering differs from the decoded public key ordering.
	for _, name := range []string{"x!", "x/", "x%", "xA", "x中文"} {
		if _, err := st.Create(ctx, objstore.Object{Key: objstore.Key{Scope: "project", Kind: "projection", Name: name}, Data: []byte("payload"), Labels: map[string]string{"env": "test"}}); err != nil {
			t.Fatal(err)
		}
	}
	full := objstore.Range{Scope: "project", Kind: "projection", NamePrefix: "x"}
	projected := full
	projected.Limit = 2
	projected.KeysOnly = true
	limited := full
	limited.Limit = 2
	all, err := st.List(ctx, full)
	if err != nil || len(all) != 5 {
		t.Fatalf("full select: %v %v", len(all), err)
	}
	keys, err := st.List(ctx, projected)
	if err != nil || len(keys) != 2 {
		t.Fatalf("projected: %v %v", len(keys), err)
	}
	limitData, err := st.List(ctx, limited)
	if err != nil || len(limitData) != 2 {
		t.Fatalf("limited: %v %v", len(limitData), err)
	}
	meta, err := objstore.ListMeta(ctx, st, projected)
	if err != nil || len(meta) != 2 {
		t.Fatalf("meta projected: %v %v", len(meta), err)
	}
	for i, k := range keys {
		if k.Key != all[i].Key || k.Revision != all[i].Revision || k.Lease != 0 || k.Data != nil || k.Labels != nil || !k.UpdatedAt.IsZero() {
			t.Fatalf("projection mismatch: %+v", k)
		}
		if meta[i].Key != k.Key || meta[i].Revision != k.Revision || meta[i].Lease != 0 || meta[i].Labels != nil || !meta[i].UpdatedAt.IsZero() {
			t.Fatalf("meta mismatch: %+v", meta[i])
		}
		if limitData[i].Key != all[i].Key || !bytes.Equal(limitData[i].Data, all[i].Data) {
			t.Fatalf("limit order mismatch")
		}
	}
	view, err := st.View(ctx, []objstore.Range{projected, full, limited})
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Objects[projected]) != 2 || len(view.Objects[full]) != 5 || len(view.Objects[limited]) != 2 || view.Objects[projected][0].Data != nil || !bytes.Equal(view.Objects[full][0].Data, all[0].Data) || view.Objects[limited][0].Key != all[0].Key {
		t.Fatalf("view projections: %+v", view)
	}
	view.Objects[limited][0].Data[0] = 'X'
	if !bytes.Equal(view.Objects[full][0].Data, all[0].Data) {
		t.Fatal("view data alias")
	}
	bad := full
	bad.Limit = -1
	if _, err := st.List(ctx, bad); !errors.Is(err, objstore.ErrInvalidRange) {
		t.Fatalf("negative limit: %v", err)
	}
	if _, err := objstore.ListMeta(ctx, st, bad); !errors.Is(err, objstore.ErrInvalidRange) {
		t.Fatalf("negative meta limit: %v", err)
	}
	if _, err := st.View(ctx, []objstore.Range{bad}); !errors.Is(err, objstore.ErrInvalidRange) {
		t.Fatalf("negative view limit: %v", err)
	}
	if _, err := st.Watch(ctx, projected); !errors.Is(err, objstore.ErrInvalidRange) {
		t.Fatalf("watch projection: %v", err)
	}
	if _, err := objstore.WatchFrom(ctx, st, view.Revision, projected); !errors.Is(err, objstore.ErrInvalidRange) {
		t.Fatalf("resume watch projection: %v", err)
	}

	lease, err := st.GrantLease(ctx, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	leased, err := st.CreateWithLease(ctx, objstore.Object{Key: objstore.Key{Scope: "project", Kind: "leased-projection", Name: "key"}, Data: []byte("payload")}, lease)
	if err != nil {
		t.Fatal(err)
	}
	leasedRange := objstore.Range{Scope: "project", Kind: "leased-projection", KeysOnly: true}
	leasedKeys, err := st.List(ctx, leasedRange)
	if err != nil || len(leasedKeys) != 1 || leasedKeys[0].Key != leased.Key || leasedKeys[0].Revision != leased.Revision || leasedKeys[0].Lease != 0 {
		t.Fatalf("leased keys-only projection = %+v %v", leasedKeys, err)
	}
	if err := st.RevokeLease(ctx, lease); err != nil {
		t.Fatal(err)
	}

	// Conditional delete checks version strictly.
	if err := st.DeleteIfRevision(ctx, k1, updated.Revision-1); !errors.Is(err, objstore.ErrConflict) {
		t.Fatalf("stale DeleteIfRevision = %v, want ErrConflict", err)
	}
	if err := st.DeleteIfRevision(ctx, k1, updated.Revision); err != nil {
		t.Fatalf("DeleteIfRevision: %v", err)
	}
	if _, err := st.Get(ctx, k1); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("Get after delete = %v, want ErrNotFound", err)
	}

	// DeleteBatch skips absent keys and counts actual deletions.
	removed, err := st.DeleteBatch(ctx, []objstore.Key{
		k1,
		{Scope: "default", Kind: "cfg", Name: "app/beta"},
		{Scope: "default", Kind: "cfg", Name: "other/gamma"},
	})
	if err != nil || removed != 2 {
		t.Fatalf("DeleteBatch = (%d, %v), want 2", removed, err)
	}
}
