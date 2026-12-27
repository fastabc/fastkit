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
		{{Object: Object{Key: k, Lease: -1}}},
		{{Object: Object{Key: k, Lease: 1, Revision: 1}, CheckOnly: true}},
		{{Object: Object{Key: k, Lease: 1, Revision: 1}, Delete: true}},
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
		{Object: Object{Key: Key{Scope: "acme", Kind: "cfg", Name: "leased"}, Lease: 1}},
		{Object: Object{Key: Key{Scope: "acme", Kind: "cfg", Name: "b"}}, Unconditional: true, Delete: true},
	}
	if err := ValidateChanges(good); err != nil {
		t.Fatalf("ValidateChanges(good) = %v", err)
	}
}

func TestFenceErrorAndFilterRevision(t *testing.T) {
	fe := &FenceError{Metadata: `{"replica_id":"r1"}`}
	if !errors.Is(fe, ErrConflict) || !errors.Is(fe, ErrFenceRejected) || !IsFenceRejected(fe) {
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

type stubStore struct{ Store }
type stubLeaseStore struct {
	stubStore
	LeaseStore
}
type wrapStore struct {
	Store
	inner Store
}

func (w *wrapStore) Unwrap() Store { return w.inner }

func TestLeaseStoreOfAndWatchFromUnsupported(t *testing.T) {
	if _, ok := LeaseStoreOf(nil); ok {
		t.Fatal("LeaseStoreOf(nil) = true")
	}
	if _, ok := LeaseStoreOf(stubStore{}); ok {
		t.Fatal("LeaseStoreOf(non-lease) = true")
	}
	base := stubLeaseStore{}
	wrapped := &wrapStore{inner: &wrapStore{inner: base}}
	got, ok := LeaseStoreOf(wrapped)
	if !ok || got != base {
		t.Fatalf("LeaseStoreOf(nested) = (%v, %v), want %v", got, ok, base)
	}
	// Cyclic Unwrapper must terminate safely instead of looping infinitely.
	a := &wrapStore{}
	b := &wrapStore{inner: a}
	a.inner = b
	if _, ok := LeaseStoreOf(a); ok {
		t.Fatal("LeaseStoreOf(cycle) = true")
	}
	if _, err := WatchFrom(t.Context(), stubStore{}, 0); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("WatchFrom(unsupported) = %v, want ErrUnsupported", err)
	}
}

type resumeStubStore struct {
	stubStore
}

func (resumeStubStore) WatchFrom(context.Context, int64, ...Range) (<-chan RevisionBatch, error) {
	return nil, nil
}

func TestKeyLeaseValidationAndSupportsResumeWatch(t *testing.T) {
	tooLong := string(make([]byte, maxKeyComponentBytes+1))
	for _, bad := range []Key{
		{Kind: "", Name: "a"},
		{Kind: "k", Name: ""},
		{Scope: "bad\nscope", Kind: "k", Name: "a"},
		{Kind: "bad\x7fkind", Name: "a"},
		{Kind: "k", Name: "a\x00b"},
		{Kind: "k", Name: tooLong},
	} {
		if err := bad.Validate(); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("Key(%+v).Validate() = %v, want ErrInvalidKey", bad, err)
		}
	}
	if err := (Key{Scope: "s", Kind: "k", Name: "dir/item"}).Validate(); err != nil {
		t.Fatalf("valid Key rejected: %v", err)
	}

	for _, bad := range []LeaseRequest{
		{Name: "", Holder: "h", TTL: 1},
		{Name: "n", Holder: "", TTL: 1},
		{Name: "n\x00x", Holder: "h", TTL: 1},
		{Name: "n", Holder: "h\n", TTL: 1},
	} {
		if err := bad.Validate(); !errors.Is(err, ErrInvalidLeaseRequest) {
			t.Fatalf("LeaseRequest(%+v).Validate() = %v, want ErrInvalidLeaseRequest", bad, err)
		}
	}
	if err := (LeaseRequest{Name: "n", Holder: "h", TTL: 0}).Validate(); !errors.Is(err, ErrInvalidLeaseTTL) {
		t.Fatalf("zero TTL Validate() = %v, want ErrInvalidLeaseTTL", err)
	}
	if err := (LeaseRequest{Name: "n", Holder: "h"}).ValidateIdentity(); err != nil {
		t.Fatalf("ValidateIdentity failed: %v", err)
	}
	if err := (LeaseRequest{Name: "", Holder: "h"}).ValidateIdentity(); !errors.Is(err, ErrInvalidLeaseRequest) {
		t.Fatalf("ValidateIdentity empty name = %v", err)
	}

	if SupportsResumeWatch(nil) || SupportsResumeWatch(stubStore{}) {
		t.Fatal("SupportsResumeWatch unexpectedly true")
	}
	if !SupportsResumeWatch(resumeStubStore{}) || !SupportsResumeWatch(NewReadOnly(resumeStubStore{})) {
		t.Fatal("SupportsResumeWatch failed to detect ResumeWatcher through ResumeWatcher wrapper")
	}
	if SupportsResumeWatch(&wrapStore{inner: resumeStubStore{}}) {
		t.Fatal("SupportsResumeWatch returned true for Unwrapper not implementing ResumeWatcher")
	}
	if SupportsResumeWatch(NewReadOnly(stubStore{})) {
		t.Fatal("SupportsResumeWatch returned true when leaf store lacks ResumeWatcher")
	}
}
