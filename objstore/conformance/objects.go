package conformance

import (
	"bytes"
	"errors"
	"testing"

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
