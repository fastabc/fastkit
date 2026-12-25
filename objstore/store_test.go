package objstore

import (
	"context"
	"errors"
	"testing"
)

func TestKeyRangeAndValidateChanges(t *testing.T) {
	if got := (Key{Kind: "k", Name: "n"}).Normalized(); got.Scope != DefaultScope {
		t.Fatalf("Normalized scope = %q, want %q", got.Scope, DefaultScope)
	}
	r := Range{Scope: "acme", Kind: "cfg", NamePrefix: "app/"}
	if !r.Matches(Key{Scope: "acme", Kind: "cfg", Name: "app/web"}) {
		t.Fatal("expected match")
	}
	if r.Matches(Key{Scope: "acme", Kind: "cfg", Name: "other/web"}) {
		t.Fatal("unexpected prefix match")
	}
	if r.Matches(Key{Scope: "other", Kind: "cfg", Name: "app/web"}) {
		t.Fatal("unexpected scope match")
	}

	k := Key{Scope: "acme", Kind: "cfg", Name: "a"}
	for _, bad := range [][]Change{
		{{Object: Object{Key: k}}, {Object: Object{Key: k}}},
		{{Object: Object{Key: k, Revision: -1}}},
		{{Object: Object{Key: k, Lease: 1}}},
		{{Object: Object{Key: k, Revision: 1}, CheckOnly: true, Delete: true}},
		{{Object: Object{Key: k, Revision: 1}, CheckOnly: true, Unconditional: true}},
		{{Object: Object{Key: k, Revision: 1}, Unconditional: true}},
		{{Object: Object{Key: k, Revision: 0}, Delete: true}},
	} {
		if err := ValidateChanges(bad); !errors.Is(err, ErrConflict) {
			t.Fatalf("ValidateChanges(%+v) = %v, want ErrConflict", bad, err)
		}
	}
	good := []Change{
		{Object: Object{Key: k, Revision: 2}, CheckOnly: true},
		{Object: Object{Key: Key{Scope: "acme", Kind: "cfg", Name: "b"}}, Unconditional: true, Delete: true},
	}
	if err := ValidateChanges(good); err != nil {
		t.Fatalf("ValidateChanges(good) = %v", err)
	}
}

func TestFenceErrorAndFilterRevision(t *testing.T) {
	fe := &FenceError{Metadata: `{"replica_id":"r1"}`}
	if !errors.Is(fe, ErrConflict) || !errors.Is(fe, ErrNotFenced) || !IsNotFenced(fe) {
		t.Fatalf("FenceError unwrap mismatch: %v", fe)
	}
	if meta, ok := FenceMetadata(fe); !ok || meta != `{"replica_id":"r1"}` {
		t.Fatalf("FenceMetadata = (%q, %v)", meta, ok)
	}

	batch := RevisionBatch{
		Revision: 7,
		Events: []Event{
			{Type: EventPut, Object: Object{Key: Key{Scope: "a", Kind: "k1", Name: "p/1"}, Data: []byte("1")}},
			{Type: EventDelete, Object: Object{Key: Key{Scope: "a", Kind: "k1", Name: "q/2"}, Data: []byte("2")}},
			{Type: EventPut, Object: Object{Key: Key{Scope: "b", Kind: "k2", Name: "p/3"}, Data: []byte("3")}},
		},
	}
	got := FilterRevision(batch, []Range{{Scope: "a", Kind: "k1", NamePrefix: "p/"}})
	if got.Revision != 7 || len(got.Events) != 1 || got.Events[0].Object.Key.Name != "p/1" {
		t.Fatalf("FilterRevision = %+v", got)
	}
	// Mutating filtered event payload does not mutate source batch.
	got.Events[0].Object.Data[0] = 'X'
	if batch.Events[0].Object.Data[0] != '1' {
		t.Fatal("FilterRevision did not clone Object.Data")
	}

	req := LeaseRequest{}
	if req.EffectiveTime().IsZero() {
		t.Fatal("EffectiveTime returned zero")
	}
	if MaxTransactionChanges(nil) != 0 {
		t.Fatal("nil MaxTransactionChanges != 0")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := UpdateJSON[map[string]string](ctx, nil, Key{}, 1, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled UpdateJSON = %v", err)
	}
}
