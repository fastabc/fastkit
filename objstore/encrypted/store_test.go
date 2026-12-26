package encrypted_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastabc/fastkit/cryptox"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/conformance"
	"github.com/fastabc/fastkit/objstore/encrypted"
	"github.com/fastabc/fastkit/objstore/memory"
)

type countingKeyRing struct {
	mu      sync.RWMutex
	active  string
	keys    map[string][32]byte
	lookups atomic.Int64
}

func newTestKeyRing(t *testing.T) *countingKeyRing {
	t.Helper()
	var k1, k2 [32]byte
	if _, err := rand.Read(k1[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := rand.Read(k2[:]); err != nil {
		t.Fatal(err)
	}
	return &countingKeyRing{
		active: "k1",
		keys:   map[string][32]byte{"k1": k1, "k2": k2},
	}
}

func (r *countingKeyRing) Active(_ context.Context) (string, [32]byte, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	k, ok := r.keys[r.active]
	if !ok {
		return "", [32]byte{}, cryptox.ErrKeyNotFound
	}
	return r.active, k, nil
}

func (r *countingKeyRing) Lookup(_ context.Context, id string) ([32]byte, error) {
	r.lookups.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	k, ok := r.keys[id]
	if !ok {
		return [32]byte{}, cryptox.ErrKeyNotFound
	}
	return k, nil
}

type encryptedBackend struct {
	*encrypted.Store
	objstore.LeaseStore
}

func TestEncryptedConformance(t *testing.T) {
	conformance.RunBackend(t, func(t *testing.T) conformance.Backend {
		mem := memory.New()
		t.Cleanup(func() { _ = mem.Close() })
		keys := newTestKeyRing(t)
		enc, err := encrypted.Wrap(mem, encrypted.Policy{
			Scope: "test-cluster",
			Kinds: map[string]bool{"cfg": true, "bundle": true, "ep": true},
			Keys:  keys,
		})
		if err != nil {
			t.Fatal(err)
		}
		return encryptedBackend{Store: enc, LeaseStore: mem}
	}, conformance.Options{})
}

func TestEncryptedZeroPlaintextListMetaAADTampingAndRekey(t *testing.T) {
	ctx := t.Context()
	mem := memory.New()
	defer func() { _ = mem.Close() }()
	keys := newTestKeyRing(t)

	enc, err := encrypted.Wrap(mem, encrypted.Policy{
		Scope: "cluster-1",
		Kinds: map[string]bool{"secret.cfg": true},
		Keys:  keys,
	})
	if err != nil {
		t.Fatal(err)
	}

	secretPayload := []byte(`{"token":"super-secret-bearer-token-987654321"}`)
	k1 := objstore.Key{Scope: "acme", Kind: "secret.cfg", Name: "db"}
	k2 := objstore.Key{Scope: "acme", Kind: "secret.cfg", Name: "cache"}
	kPub := objstore.Key{Scope: "acme", Kind: "public.cfg", Name: "banner"}

	if _, err := enc.Create(ctx, objstore.Object{Key: k1, Data: secretPayload}); err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Create(ctx, objstore.Object{Key: kPub, Data: []byte("hello-public")}); err != nil {
		t.Fatal(err)
	}

	// Raw underlying store must never contain plaintext for protected kind.
	rawObj, err := mem.Get(ctx, k1)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(rawObj.Data, []byte("super-secret")) {
		t.Fatalf("plaintext leaked into raw store: %s", rawObj.Data)
	}
	rawPub, err := mem.Get(ctx, kPub)
	if err != nil || string(rawPub.Data) != "hello-public" {
		t.Fatalf("unprotected kind altered: %+v %v", rawPub, err)
	}

	// ListMeta must not trigger any key lookup or decryption.
	beforeLookups := keys.lookups.Load()
	metas, err := objstore.ListMeta(ctx, enc, objstore.Range{Scope: "acme", Kind: "secret.cfg"})
	if err != nil || len(metas) != 1 || metas[0].Key != k1 {
		t.Fatalf("ListMeta = (%+v, %v)", metas, err)
	}
	if keys.lookups.Load() != beforeLookups {
		t.Fatalf("ListMeta unexpectedly triggered %d key lookups", keys.lookups.Load()-beforeLookups)
	}

	// Cross-key ciphertext substitution fails AAD authentication.
	if _, err := mem.Create(ctx, objstore.Object{Key: k2, Data: rawObj.Data}); err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Get(ctx, k2); !errors.Is(err, encrypted.ErrInvalidCiphertext) {
		t.Fatalf("substituted ciphertext accepted: %v", err)
	}
	if err := mem.Delete(ctx, k2); err != nil {
		t.Fatal(err)
	}

	// Cross-scope (different cluster) decryption fails AAD authentication.
	otherScope, err := encrypted.Wrap(mem, encrypted.Policy{
		Scope: "cluster-2",
		Kinds: map[string]bool{"secret.cfg": true},
		Keys:  keys,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := otherScope.Get(ctx, k1); !errors.Is(err, encrypted.ErrInvalidCiphertext) {
		t.Fatalf("cross-scope decryption accepted: %v", err)
	}

	// Rotate active key to k2, run Rekey, delete k1, and verify decryption still succeeds.
	keys.mu.Lock()
	keys.active = "k2"
	keys.mu.Unlock()
	n, err := enc.Rekey(ctx, objstore.Range{Scope: "acme", Kind: "secret.cfg"})
	if err != nil || n != 1 {
		t.Fatalf("Rekey = (%d, %v), want 1", n, err)
	}
	// Second Rekey is a no-op.
	n2, err := enc.Rekey(ctx, objstore.Range{Scope: "acme", Kind: "secret.cfg"})
	if err != nil || n2 != 0 {
		t.Fatalf("second Rekey = (%d, %v), want 0", n2, err)
	}
	keys.mu.Lock()
	delete(keys.keys, "k1")
	keys.mu.Unlock()

	got, err := enc.Get(ctx, k1)
	if err != nil || !bytes.Equal(got.Data, secretPayload) {
		t.Fatalf("Get after Rekey + old-key deletion = (%q, %v)", got.Data, err)
	}
}

func TestEncryptedAllowPlaintextMigrationAndWatchFailClosed(t *testing.T) {
	ctx := t.Context()
	mem := memory.New()
	defer func() { _ = mem.Close() }()
	keys := newTestKeyRing(t)

	legacyKey := objstore.Key{Scope: "default", Kind: "appcfg", Name: "legacy"}
	if _, err := mem.Create(ctx, objstore.Object{Key: legacyKey, Data: []byte(`{"legacy":true}`)}); err != nil {
		t.Fatal(err)
	}

	strict, err := encrypted.Wrap(mem, encrypted.Policy{
		Scope: "c1",
		Kinds: map[string]bool{"appcfg": true},
		Keys:  keys,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := strict.Get(ctx, legacyKey); !errors.Is(err, encrypted.ErrInvalidCiphertext) {
		t.Fatalf("strict mode accepted plaintext: %v", err)
	}

	migrating, err := encrypted.Wrap(mem, encrypted.Policy{
		Scope:              "c1",
		Kinds:              map[string]bool{"appcfg": true},
		Keys:               keys,
		AllowPlaintextRead: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := migrating.Get(ctx, legacyKey)
	if err != nil || string(got.Data) != `{"legacy":true}` {
		t.Fatalf("migrating Get = (%q, %v)", got.Data, err)
	}
	// Rekey upgrades legacy plaintext into ciphertext under active key.
	n, err := migrating.Rekey(ctx, objstore.Range{Kind: "appcfg"})
	if err != nil || n != 1 {
		t.Fatalf("migrating Rekey = (%d, %v)", n, err)
	}
	gotStrict, err := strict.Get(ctx, legacyKey)
	if err != nil || string(gotStrict.Data) != `{"legacy":true}` {
		t.Fatalf("strict Get after migration = (%q, %v)", gotStrict.Data, err)
	}

	// Tampered envelope still fails closed even when AllowPlaintextRead is true.
	tamperedKey := objstore.Key{Scope: "default", Kind: "appcfg", Name: "bad-env"}
	if _, err := mem.Create(ctx, objstore.Object{
		Key:  tamperedKey,
		Data: []byte(`{"enc":"fastkit.objstore.v1","v":1,"kid":"k1","ct":"not-valid"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := migrating.Get(ctx, tamperedKey); !errors.Is(err, encrypted.ErrInvalidCiphertext) {
		t.Fatalf("tampered envelope accepted under AllowPlaintextRead: %v", err)
	}

	// Watch closes stream fail-closed if a corrupt protected event arrives.
	wCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, err := strict.Watch(wCtx, objstore.Range{Kind: "appcfg"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Put(ctx, objstore.Object{
		Key:  objstore.Key{Scope: "default", Kind: "appcfg", Name: "corrupt-watch"},
		Data: []byte("unencrypted-garbage"),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("watch delivered undecryptable event instead of closing fail-closed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch did not close on undecryptable event")
	}
}

func TestEncryptedScopePolicyProtectAllLeaseStoreOfAndWatchFrom(t *testing.T) {
	ctx := t.Context()
	mem := memory.New()
	defer func() { _ = mem.Close() }()
	keys := newTestKeyRing(t)

	// Invalid scopes and conflicting/empty Policies fail closed.
	for _, pol := range []encrypted.Policy{
		{Scope: "", ProtectAll: true, Keys: keys},
		{Scope: " leading-space", ProtectAll: true, Keys: keys},
		{Scope: "has\x00nul", ProtectAll: true, Keys: keys},
		{Scope: "has\nnewline", ProtectAll: true, Keys: keys},
		{Scope: "valid:scope", Keys: keys}, // neither Kinds nor ProtectAll
		{Scope: "valid:scope", ProtectAll: true, Kinds: map[string]bool{"a": true}, Keys: keys},
	} {
		if _, err := encrypted.Wrap(mem, pol); !errors.Is(err, encrypted.ErrInvalidPolicy) {
			t.Fatalf("Wrap(%+v) = %v, want ErrInvalidPolicy", pol, err)
		}
	}

	// Host-realistic scopes with ':' and '/' (e.g. TrustDomain:ControllerID, SPIFFE URI) are accepted.
	enc, err := encrypted.Wrap(mem, encrypted.Policy{
		Scope:      "spiffe://example.local/prod:ctrl-1",
		ProtectAll: true,
		Keys:       keys,
	})
	if err != nil {
		t.Fatalf("Wrap(ProtectAll, rich scope): %v", err)
	}

	// LeaseStoreOf unwraps through encrypted.Store and encrypted.Fenced.
	ls, ok := objstore.LeaseStoreOf(enc)
	if !ok || ls != mem {
		t.Fatalf("LeaseStoreOf(enc) = (%v, %v), want mem", ls, ok)
	}
	lease, acquired, err := ls.AcquireLease(ctx, objstore.LeaseRequest{
		Name: "ctrl", Holder: "r1", Metadata: "meta-1", TTL: 30 * time.Second,
	})
	if err != nil || !acquired {
		t.Fatalf("AcquireLease = (%+v, %v, %v)", lease, acquired, err)
	}
	fenced := enc.Fenced(objstore.StaticFence("ctrl", "r1", lease.Token))
	if ls2, ok := objstore.LeaseStoreOf(fenced); !ok || ls2 == nil {
		t.Fatalf("LeaseStoreOf(enc.Fenced) = (%v, %v)", ls2, ok)
	}

	// ProtectAll encrypts arbitrary kinds (including fenced writes).
	k1 := objstore.Key{Scope: "default", Kind: "cert.account", Name: "acme"}
	k2 := objstore.Key{Scope: "default", Kind: "iam.KVEntry", Name: "session/1"}
	snap, err := enc.View(ctx, []objstore.Range{{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fenced.Create(ctx, objstore.Object{Key: k1, Data: []byte("acme-key-secret")}); err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Create(ctx, objstore.Object{Key: k2, Data: []byte("session-token-secret")}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key    objstore.Key
		needle string
	}{
		{k1, "acme-key-secret"},
		{k2, "session-token-secret"},
	} {
		raw, err := mem.Get(ctx, tc.key)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw.Data, []byte(tc.needle)) {
			t.Fatalf("ProtectAll leaked plaintext for %+v", tc.key)
		}
	}

	// WatchFrom replays encrypted gap events decrypted transparently.
	wCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, err := objstore.WatchFrom(wCtx, enc, snap.Revision, objstore.Range{Kind: "iam.KVEntry"})
	if err != nil {
		t.Fatalf("WatchFrom(enc): %v", err)
	}
	select {
	case batch, open := <-ch:
		if !open || len(batch.Events) != 1 || string(batch.Events[0].Object.Data) != "session-token-secret" {
			t.Fatalf("unexpected WatchFrom(enc) batch: open=%v batch=%+v", open, batch)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WatchFrom(enc)")
	}

	// Rekey rotates all kinds under ProtectAll.
	keys.mu.Lock()
	keys.active = "k2"
	keys.mu.Unlock()
	n, err := enc.Rekey(ctx, objstore.Range{})
	if err != nil || n != 2 {
		t.Fatalf("ProtectAll Rekey = (%d, %v), want 2", n, err)
	}
}

type watchCancelSpyStore struct {
	objstore.Store
	upstreamCanceled chan struct{}
}

func (s *watchCancelSpyStore) Watch(ctx context.Context, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	ch, err := s.Store.Watch(ctx, ranges...)
	if err != nil {
		return nil, err
	}
	go func() {
		<-ctx.Done()
		select {
		case <-s.upstreamCanceled:
		default:
			close(s.upstreamCanceled)
		}
	}()
	return ch, nil
}

func TestEncryptedFKE2LegacyJSONv1WatchCancelAndRekeyReport(t *testing.T) {
	ctx := t.Context()
	mem := memory.New()
	defer func() { _ = mem.Close() }()
	keys := newTestKeyRing(t)

	spy := &watchCancelSpyStore{Store: mem, upstreamCanceled: make(chan struct{})}
	enc, err := encrypted.Wrap(spy, encrypted.Policy{
		Scope:      "cluster-bin",
		ProtectAll: true,
		Keys:       keys,
	})
	if err != nil {
		t.Fatal(err)
	}

	// ProtectAll writes FKE2 binary envelope and rejects invalid keys fail-closed.
	if _, err := enc.Create(ctx, objstore.Object{Key: objstore.Key{Kind: "", Name: "x"}, Data: []byte("no")}); !errors.Is(err, objstore.ErrInvalidKey) {
		t.Fatalf("empty kind Create = %v, want ErrInvalidKey", err)
	}
	kBin := objstore.Key{Scope: "default", Kind: "cfg", Name: "fke2"}
	if _, err := enc.Create(ctx, objstore.Object{Key: kBin, Data: []byte("binary-secret")}); err != nil {
		t.Fatal(err)
	}
	rawBin, err := mem.Get(ctx, kBin)
	if err != nil || !bytes.HasPrefix(rawBin.Data, []byte("FKE2")) {
		t.Fatalf("raw envelope = %q (%v), want FKE2 prefix", rawBin.Data[:min(4, len(rawBin.Data))], err)
	}

	// Hand-craft a legacy JSON v1 envelope sealed with k1 and confirm backward-compatible read + RekeyWithReport upgrade.
	kLegacy := objstore.Key{Scope: "default", Kind: "cfg", Name: "legacy-json-v1"}
	k1 := keys.keys["k1"]
	block, err := aes.NewCipher(k1[:])
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	_, _ = rand.Read(nonce)
	var aad []byte
	for _, p := range [...]string{"fastkit.objstore.enc.v1", "cluster-bin", "default", "cfg", "legacy-json-v1", "k1"} {
		aad = binary.BigEndian.AppendUint32(aad, uint32(len(p)))
		aad = append(aad, p...)
	}
	ct := gcm.Seal(nonce, nonce, []byte("legacy-v1-secret"), aad)
	legacyRaw, err := json.Marshal(struct {
		Enc string `json:"enc"`
		V   int    `json:"v"`
		KID string `json:"kid"`
		CT  string `json:"ct"`
	}{
		Enc: "fastkit.objstore.v1",
		V:   1,
		KID: "k1",
		CT:  base64.RawURLEncoding.EncodeToString(ct),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Create(ctx, objstore.Object{Key: kLegacy, Data: legacyRaw}); err != nil {
		t.Fatal(err)
	}
	gotLegacy, err := enc.Get(ctx, kLegacy)
	if err != nil || string(gotLegacy.Data) != "legacy-v1-secret" {
		t.Fatalf("legacy JSON v1 Get = (%q, %v)", gotLegacy.Data, err)
	}

	// Rotate to k2 and verify RekeyWithReport upgrades both objects to FKE2 under k2.
	keys.mu.Lock()
	keys.active = "k2"
	keys.mu.Unlock()
	rep, err := enc.RekeyWithReport(ctx, objstore.Range{Kind: "cfg"}, encrypted.RekeyOptions{MaxObjects: 10})
	if err != nil || rep.Scanned != 2 || rep.Rekeyed != 2 || rep.Skipped != 0 {
		t.Fatalf("RekeyWithReport = (%+v, %v)", rep, err)
	}
	rawUpgraded, err := mem.Get(ctx, kLegacy)
	if err != nil || !bytes.HasPrefix(rawUpgraded.Data, []byte("FKE2")) {
		t.Fatalf("upgraded legacy object prefix = %q, want FKE2", rawUpgraded.Data[:min(4, len(rawUpgraded.Data))])
	}

	// Undecryptable watch event must cancel upstream Watch context immediately (BUG-06).
	wCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, err := enc.Watch(wCtx, objstore.Range{Kind: "cfg"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Put(ctx, objstore.Object{
		Key:  objstore.Key{Scope: "default", Kind: "cfg", Name: "corrupt-upstream"},
		Data: []byte("not-encrypted"),
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case _, open := <-ch:
		if open {
			t.Fatal("watch delivered corrupt event")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch did not close")
	}
	select {
	case <-spy.upstreamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream watch context was not canceled after decrypt failure")
	}

	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func BenchmarkEncryptedPutGetListRekey(b *testing.B) {
	ctx := context.Background()
	var k1, k2 [32]byte
	_, _ = rand.Read(k1[:])
	_, _ = rand.Read(k2[:])
	ring, err := cryptox.NewStaticKeyRing("k1", map[string][32]byte{"k1": k1, "k2": k2})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = ring.Close() })

	payload := bytes.Repeat([]byte("s"), 512)
	b.Run("Put", func(b *testing.B) {
		mem := memory.New()
		b.Cleanup(func() { _ = mem.Close() })
		enc, _ := encrypted.Wrap(mem, encrypted.Policy{Scope: "bench", ProtectAll: true, Keys: ring})
		obj := objstore.Object{Key: objstore.Key{Scope: "default", Kind: "cfg", Name: "hot"}, Data: payload}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if _, err := enc.Put(ctx, obj); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Get", func(b *testing.B) {
		mem := memory.New()
		b.Cleanup(func() { _ = mem.Close() })
		enc, _ := encrypted.Wrap(mem, encrypted.Policy{Scope: "bench", ProtectAll: true, Keys: ring})
		k := objstore.Key{Scope: "default", Kind: "cfg", Name: "hot"}
		if _, err := enc.Create(ctx, objstore.Object{Key: k, Data: payload}); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if _, err := enc.Get(ctx, k); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("List100", func(b *testing.B) {
		mem := memory.New()
		b.Cleanup(func() { _ = mem.Close() })
		enc, _ := encrypted.Wrap(mem, encrypted.Policy{Scope: "bench", ProtectAll: true, Keys: ring})
		for i := range 100 {
			k := objstore.Key{Scope: "default", Kind: "cfg", Name: fmt.Sprintf("k-%03d", i)}
			if _, err := enc.Create(ctx, objstore.Object{Key: k, Data: payload}); err != nil {
				b.Fatal(err)
			}
		}
		r := objstore.Range{Scope: "default", Kind: "cfg"}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if items, err := enc.List(ctx, r); err != nil || len(items) != 100 {
				b.Fatalf("List = (%d, %v)", len(items), err)
			}
		}
	})
}
