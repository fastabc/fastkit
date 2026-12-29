package bbolt_test

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/fastabc/fastkit/cryptox"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/bbolt"
	"github.com/fastabc/fastkit/objstore/conformance"
	"github.com/fastabc/fastkit/objstore/encrypted"
)

func openTestStore(t *testing.T, opts bbolt.Options) *bbolt.Store {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	st, err := bbolt.Open(dir, opts)
	if err != nil {
		t.Fatalf("bbolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestConformance(t *testing.T) {
	conformance.RunBackend(t, func(t *testing.T) conformance.Backend {
		return openTestStore(t, bbolt.Options{NoSync: true})
	}, conformance.Options{
		ObjectLeaseTTL: 80 * time.Millisecond,
	})
}

func TestPersistenceAndReopen(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "durable")

	has, err := bbolt.HasState(dir)
	if err != nil || has {
		t.Fatalf("HasState before open = (%v, %v), want (false, nil)", has, err)
	}

	st, err := bbolt.Open(dir, bbolt.Options{NoSync: false})
	if err != nil {
		t.Fatalf("Open durable: %v", err)
	}
	k := objstore.Key{Scope: "tenant-a", Kind: "cfg", Name: "main"}
	created, err := st.Create(ctx, objstore.Object{
		Key:    k,
		Data:   []byte(`{"hello":"bbolt"}`),
		Labels: map[string]string{"tier": "prod"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	lease, ok, err := st.AcquireLease(ctx, objstore.LeaseRequest{
		Name: "leader", Holder: "node-1", Metadata: "meta-1", TTL: time.Minute,
	})
	if err != nil || !ok {
		t.Fatalf("AcquireLease: (%+v, %v, %v)", lease, ok, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	has, err = bbolt.HasState(dir)
	if err != nil || !has {
		t.Fatalf("HasState after close = (%v, %v), want (true, nil)", has, err)
	}

	// Verify read-only view against persisted file.
	ro, err := bbolt.OpenReadOnly(dir, bbolt.ReadOnlyOptions{})
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	gotRO, err := ro.Get(ctx, k)
	if err != nil || gotRO.Revision != created.Revision || !bytes.Equal(gotRO.Data, created.Data) {
		t.Fatalf("OpenReadOnly Get = (%+v, %v)", gotRO, err)
	}
	if _, err := ro.Put(ctx, gotRO); !errors.Is(err, objstore.ErrReadOnly) {
		t.Fatalf("OpenReadOnly Put = %v, want ErrReadOnly", err)
	}
	if err := ro.Close(); err != nil {
		t.Fatalf("OpenReadOnly Close: %v", err)
	}

	// Reopen read-write and verify revisions keep advancing monotonically.
	st2, err := bbolt.Open(dir, bbolt.Options{})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	t.Cleanup(func() {
		if err := st2.Close(); err != nil {
			t.Errorf("st2.Close: %v", err)
		}
	})
	got, err := st2.Get(ctx, k)
	if err != nil || got.Revision != created.Revision || got.Labels["tier"] != "prod" {
		t.Fatalf("Reopen Get = (%+v, %v)", got, err)
	}
	got.Data = []byte(`{"hello":"bbolt-v2"}`)
	updated, err := st2.Put(ctx, got)
	if err != nil || updated.Revision <= created.Revision {
		t.Fatalf("Reopen Put = (%+v, %v)", updated, err)
	}
	// WatchFrom an older revision than the reopened process's empty ring closes cleanly for resync.
	ch, err := st2.WatchFrom(ctx, created.Revision-1, objstore.Range{Scope: "tenant-a", Kind: "cfg"})
	if err != nil {
		t.Fatalf("WatchFrom compacted: %v", err)
	}
	if _, open := <-ch; open {
		t.Fatalf("expected closed channel when afterRevision precedes ring history")
	}
}

func TestEncryptedWrapAndZeroPayloadListMeta(t *testing.T) {
	ctx := t.Context()
	st := openTestStore(t, bbolt.Options{})
	var rawKey [32]byte
	if _, err := rand.Read(rawKey[:]); err != nil {
		t.Fatal(err)
	}
	ring, err := cryptox.NewStaticKeyRing("k1", map[string][32]byte{"k1": rawKey})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := ring.Close(); err != nil {
			t.Errorf("ring.Close: %v", err)
		}
	})

	enc, err := encrypted.Wrap(st, encrypted.Policy{
		Scope:      "scope://test/bbolt:1",
		ProtectAll: true,
		Keys:       ring,
	})
	if err != nil {
		t.Fatalf("encrypted.Wrap: %v", err)
	}
	k := objstore.Key{Scope: "sec", Kind: "secret", Name: "cert-1"}
	secret := []byte("-----BEGIN PRIVATE KEY-----\nTOPSECRET\n-----END PRIVATE KEY-----")
	if _, err := enc.Create(ctx, objstore.Object{Key: k, Data: secret, Labels: map[string]string{"k": "v"}}); err != nil {
		t.Fatalf("enc.Create: %v", err)
	}
	// Verify underlying bbolt stores ciphertext, not plaintext.
	raw, err := st.Get(ctx, k)
	if err != nil {
		t.Fatalf("raw Get: %v", err)
	}
	if bytes.Contains(raw.Data, []byte("TOPSECRET")) {
		t.Fatalf("plaintext leaked into underlying bbolt record")
	}
	got, err := enc.Get(ctx, k)
	if err != nil || !bytes.Equal(got.Data, secret) {
		t.Fatalf("enc.Get mismatch: err=%v", err)
	}
	metas, err := objstore.ListMeta(ctx, enc, objstore.Range{Scope: "sec", Kind: "secret"})
	if err != nil || len(metas) != 1 || metas[0].Key != k {
		t.Fatalf("enc ListMeta = (%+v, %v)", metas, err)
	}
	if ls, ok := objstore.LeaseStoreOf(enc); !ok || ls != st {
		t.Fatalf("LeaseStoreOf(enc) = (%v, %v), want st", ls, ok)
	}
	if !objstore.SupportsResumeWatch(enc) {
		t.Fatalf("SupportsResumeWatch(enc) = false")
	}
}

func TestCompactToAndConcurrentCAS(t *testing.T) {
	ctx := t.Context()
	st := openTestStore(t, bbolt.Options{})

	// Concurrent CAS increments on one counter key.
	counterKey := objstore.Key{Scope: "conc", Kind: "counter", Name: "n"}
	const workers = 8
	const perWorker = 10
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWorker {
				_, err := objstore.UpdateJSON[int](ctx, st, counterKey, workers*perWorker, func(v *int, _ bool) error {
					*v++
					return nil
				})
				if err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent UpdateJSON failed: %v", err)
	}
	got, err := st.Get(ctx, counterKey)
	if err != nil || string(got.Data) != fmt.Sprintf("%d", workers*perWorker) {
		t.Fatalf("counter = (%q, %v), want %d", string(got.Data), err, workers*perWorker)
	}

	// Bulk write + delete, then CompactTo distinct file.
	payload := bytes.Repeat([]byte("A"), 4096)
	var keys []objstore.Key
	for i := range 200 {
		k := objstore.Key{Scope: "bulk", Kind: "blob", Name: fmt.Sprintf("k-%04d", i)}
		keys = append(keys, k)
		if _, err := st.Create(ctx, objstore.Object{Key: k, Data: payload}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.DeleteBatch(ctx, keys[:190]); err != nil {
		t.Fatal(err)
	}
	id, err := st.GrantLease(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutWithLease(ctx, objstore.Object{Key: keys[199], Data: payload, Labels: map[string]string{"a": "b"}}, id); err != nil {
		t.Fatal(err)
	}
	ranges := []objstore.Range{{}}
	want, err := st.View(ctx, ranges)
	if err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(t.TempDir(), "backup")
	if err := os.Mkdir(backup, 0700); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(backup, "state.bolt")
	if err := st.CompactTo(ctx, dest); err != nil {
		t.Fatalf("CompactTo: %v", err)
	}
	ro, err := bbolt.OpenReadOnly(filepath.Dir(dest), bbolt.ReadOnlyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	restored, err := ro.View(ctx, ranges)
	if err != nil || !reflect.DeepEqual(want, restored) {
		t.Fatalf("compact copy mismatch at revision %d: %v", want.Revision, err)
	}
	origInfo, err := os.Stat(filepath.Join(st.Dir(), "state.bolt"))
	if err != nil {
		t.Fatal(err)
	}
	compInfo, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if compInfo.Size() == 0 || compInfo.Size() >= origInfo.Size() {
		t.Fatalf("expected compacted size (%d) < original size (%d)", compInfo.Size(), origInfo.Size())
	}
}

func TestValidationAndExclusiveLock(t *testing.T) {
	if _, err := bbolt.Open("relative/dir", bbolt.Options{}); !errors.Is(err, bbolt.ErrMissingDir) {
		t.Fatalf("Open(relative) = %v, want ErrMissingDir", err)
	}
	if _, err := bbolt.Open("/", bbolt.Options{}); !errors.Is(err, bbolt.ErrMissingDir) {
		t.Fatalf("Open(root) = %v, want ErrMissingDir", err)
	}
	dir := filepath.Join(t.TempDir(), "locked")
	st1, err := bbolt.Open(dir, bbolt.Options{NoSync: true})
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st1.Close(); err != nil {
			t.Errorf("st1.Close: %v", err)
		}
	})
	if _, err := bbolt.Open(dir, bbolt.Options{NoSync: true}); err == nil {
		t.Fatalf("expected second concurrent Open on same dir to fail lock")
	}
}
