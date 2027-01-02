package cryptox

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func randomKey32(t *testing.T) [32]byte {
	t.Helper()
	var k [32]byte
	if _, err := rand.Read(k[:]); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestValidKeyID(t *testing.T) {
	for _, good := range []string{"k1", "key-2026_01.v2", "A", strings.Repeat("a", 128)} {
		if !ValidKeyID(good) {
			t.Fatalf("expected valid keyID %q", good)
		}
	}
	for _, bad := range []string{"", ".", "..", ".hidden", "../x", "a/b", "a:b", "a b", strings.Repeat("a", 129)} {
		if ValidKeyID(bad) {
			t.Fatalf("expected invalid keyID %q", bad)
		}
	}
}

func TestStaticKeyRingLifecycle(t *testing.T) {
	ctx := t.Context()
	k1 := randomKey32(t)
	k2 := randomKey32(t)

	if _, err := NewStaticKeyRing("missing", map[string][32]byte{"k1": k1}); !errors.Is(err, ErrInvalidKeyConfig) {
		t.Fatalf("missing active: got %v", err)
	}
	if _, err := NewStaticKeyRing("k1", map[string][32]byte{"k1": {}}); !errors.Is(err, ErrInvalidKeyMaterial) {
		t.Fatalf("zero key: got %v", err)
	}
	if _, err := NewStaticKeyRing("k1", map[string][32]byte{"k1": k1, ".bad": k2}); !errors.Is(err, ErrInvalidKeyID) {
		t.Fatalf("bad id: got %v", err)
	}

	ring, err := NewStaticKeyRing("k2", map[string][32]byte{"k1": k1, "k2": k2})
	if err != nil {
		t.Fatal(err)
	}
	id, got, err := ring.Active(ctx)
	if err != nil || id != "k2" || got != k2 {
		t.Fatalf("Active = (%q, %x, %v)", id, got, err)
	}
	got1, err := ring.Lookup(ctx, "k1")
	if err != nil || got1 != k1 {
		t.Fatalf("Lookup(k1) = (%x, %v)", got1, err)
	}
	if _, err := ring.Lookup(ctx, "k3"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Lookup(k3) = %v, want ErrKeyNotFound", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := ring.Active(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Active = %v", err)
	}
	if err := ring.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ring.Close(); err != nil {
		t.Fatalf("second Close = %v", err)
	}
	if _, _, err := ring.Active(ctx); !errors.Is(err, ErrKeyRingClosed) {
		t.Fatalf("Active after Close = %v", err)
	}
	if _, err := ring.Lookup(ctx, "k1"); !errors.Is(err, ErrKeyRingClosed) {
		t.Fatalf("Lookup after Close = %v", err)
	}
}

func TestFileKeyRingRotationAndHardening(t *testing.T) {
	ctx := t.Context()
	base := t.TempDir()
	keyDir := filepath.Join(base, "keys")
	if err := os.Mkdir(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	k1 := randomKey32(t)
	k2 := randomKey32(t)
	if err := os.WriteFile(filepath.Join(keyDir, "k1.key"), k1[:], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, "active"), []byte("k1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ring, err := OpenFileKeyRing(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ring.Close() }()

	if ring.Dir() == "" {
		t.Fatal("expected resolved Dir()")
	}
	id, got, err := ring.Active(ctx)
	if err != nil || id != "k1" || got != k1 {
		t.Fatalf("Active = (%q, %x, %v)", id, got, err)
	}

	// Rotate atomically without reopening FileKeyRing.
	if err := os.WriteFile(filepath.Join(keyDir, "k2.key"), k2[:], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, "active.tmp"), []byte("k2\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(keyDir, "active.tmp"), filepath.Join(keyDir, "active")); err != nil {
		t.Fatal(err)
	}
	id, got, err = ring.Active(ctx)
	if err != nil || id != "k2" || got != k2 {
		t.Fatalf("rotated Active = (%q, %x, %v)", id, got, err)
	}
	gotOld, err := ring.Lookup(ctx, "k1")
	if err != nil || gotOld != k1 {
		t.Fatalf("historical Lookup(k1) = (%x, %v)", gotOld, err)
	}
	if _, err := ring.Lookup(ctx, "missing"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("missing key = %v, want ErrKeyNotFound", err)
	}

	// Reject short and all-zero keys.
	if err := os.WriteFile(filepath.Join(keyDir, "short.key"), []byte("1234"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ring.Lookup(ctx, "short"); !errors.Is(err, ErrInvalidKeyMaterial) {
		t.Fatalf("short key = %v", err)
	}
	var zeros [32]byte
	if err := os.WriteFile(filepath.Join(keyDir, "zero.key"), zeros[:], 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ring.Lookup(ctx, "zero"); !errors.Is(err, ErrInvalidKeyMaterial) {
		t.Fatalf("zero key = %v", err)
	}

	if runtime.GOOS != "windows" {
		// Reject group/world readable key file or directory and symlinked key dir.
		if err := os.Chmod(filepath.Join(keyDir, "k2.key"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ring.Lookup(ctx, "k2"); err == nil {
			t.Fatal("accepted world-readable key file")
		}
		_ = os.Chmod(filepath.Join(keyDir, "k2.key"), 0o600)

		badDir := filepath.Join(base, "world-dir")
		if err := os.Mkdir(badDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenFileKeyRing(badDir); err == nil {
			t.Fatal("accepted 0755 key directory")
		}
		linkDir := filepath.Join(base, "link-dir")
		if err := os.Symlink(keyDir, linkDir); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenFileKeyRing(linkDir); err == nil {
			t.Fatal("accepted symlinked key directory")
		}
	}

	if err := ring.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ring.Active(ctx); !errors.Is(err, ErrKeyRingClosed) {
		t.Fatalf("Active after Close = %v", err)
	}
}

func TestDeriveSubKeyAndDomainKeyRing(t *testing.T) {
	ctx := t.Context()
	k1 := randomKey32(t)
	k2 := randomKey32(t)
	master, err := NewStaticKeyRing("k1", map[string][32]byte{"k1": k1, "k2": k2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = master.Close() }()

	appRing, err := NewDomainKeyRing(master, "cluster-a", "example.appconfig.v1")
	if err != nil {
		t.Fatal(err)
	}
	certRing, err := NewDomainKeyRing(master, "cluster-a", "example.certdist.v1")
	if err != nil {
		t.Fatal(err)
	}
	otherCluster, err := NewDomainKeyRing(master, "cluster-b", "example.appconfig.v1")
	if err != nil {
		t.Fatal(err)
	}

	idA, keyA, err := appRing.Active(ctx)
	if err != nil || idA != "k1" {
		t.Fatalf("appRing.Active = (%q, %v)", idA, err)
	}
	idC, keyC, err := certRing.Active(ctx)
	if err != nil || idC != "k1" {
		t.Fatalf("certRing.Active = (%q, %v)", idC, err)
	}
	_, keyB, err := otherCluster.Active(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if keyA == k1 || keyA == keyC || keyA == keyB || keyC == keyB {
		t.Fatal("derived subkeys must be distinct from master and across domains/clusters")
	}
	// Deterministic lookup matches Active.
	lookupA, err := appRing.Lookup(ctx, "k1")
	if err != nil || lookupA != keyA {
		t.Fatalf("deterministic Lookup mismatch: %v", err)
	}
	lookupA2, err := appRing.Lookup(ctx, "k2")
	if err != nil || lookupA2 == keyA || lookupA2 == k2 {
		t.Fatalf("Lookup(k2) invalid: %v", err)
	}
	if _, err := DeriveSubKey([32]byte{}, "salt", "domain"); !errors.Is(err, ErrInvalidKeyMaterial) {
		t.Fatalf("zero master err = %v", err)
	}
	if _, err := DeriveSubKey(k1, "", "domain"); !errors.Is(err, ErrInvalidKeyConfig) {
		t.Fatalf("empty salt err = %v", err)
	}
	if _, err := NewDomainKeyRing(nil, "s", "d"); !errors.Is(err, ErrInvalidKeyConfig) {
		t.Fatalf("nil master err = %v", err)
	}
}

type countingRing struct {
	inner         KeyRing
	activeLookups atomic.Int64
	idLookups     atomic.Int64
}

func (c *countingRing) Active(ctx context.Context) (string, [32]byte, error) {
	c.activeLookups.Add(1)
	return c.inner.Active(ctx)
}

func (c *countingRing) Lookup(ctx context.Context, id string) ([32]byte, error) {
	c.idLookups.Add(1)
	return c.inner.Lookup(ctx, id)
}

func (c *countingRing) Unwrap() KeyRing { return c.inner }

func TestFileKeyRingOfAndCachedKeyRing(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "kr")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rawKey := randomKey32(t)
	if err := os.WriteFile(filepath.Join(dir, "k1.key"), rawKey[:], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "active"), []byte("k1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fr, err := OpenFileKeyRing(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fr.Close() }()

	dom, err := NewDomainKeyRing(fr, "cluster-x", "example.domain.v1")
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := FileKeyRingOf(dom); !ok || got != fr {
		t.Fatalf("FileKeyRingOf(dom) = (%v, %v), want %v", got, ok, fr)
	}
	if _, ok := FileKeyRingOf(nil); ok {
		t.Fatal("FileKeyRingOf(nil) = true")
	}

	cnt := &countingRing{inner: dom}
	cached, err := NewCachedKeyRing(cnt, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := FileKeyRingOf(cached); !ok || got != fr {
		t.Fatalf("FileKeyRingOf(cached) = (%v, %v), want %v", got, ok, fr)
	}

	id1, k1, err := cached.Active(ctx)
	if err != nil || id1 == "" {
		t.Fatalf("cached.Active 1: (%q, %v)", id1, err)
	}
	id2, k2, err := cached.Active(ctx)
	if err != nil || id2 != id1 || k2 != k1 {
		t.Fatalf("cached.Active 2 mismatch: (%q, %v)", id2, err)
	}
	if cnt.activeLookups.Load() != 1 {
		t.Fatalf("activeLookups = %d, want 1 (cache hit)", cnt.activeLookups.Load())
	}
	lk1, err := cached.Lookup(ctx, id1)
	if err != nil || lk1 != k1 {
		t.Fatalf("cached.Lookup 1 = %v", err)
	}
	if cnt.idLookups.Load() != 0 {
		t.Fatalf("idLookups = %d, want 0 (warmed by Active)", cnt.idLookups.Load())
	}
	cached.Invalidate()
	if _, err := cached.Lookup(ctx, id1); err != nil {
		t.Fatal(err)
	}
	if cnt.idLookups.Load() != 1 {
		t.Fatalf("idLookups after Invalidate = %d, want 1", cnt.idLookups.Load())
	}
	if err := cached.Close(); err != nil {
		t.Fatalf("cached.Close: %v", err)
	}
	if _, _, err := cached.Active(ctx); !errors.Is(err, ErrKeyRingClosed) {
		t.Fatalf("Active after Close = %v, want ErrKeyRingClosed", err)
	}
}

// A wrapper can be a non-comparable value; walking two such wrappers must not
// depend on interface comparison. The depth budget also stops cyclic chains.
type ringLink []KeyRing

func (r ringLink) Active(ctx context.Context) (string, [32]byte, error) {
	return r[0].Active(ctx)
}
func (r ringLink) Lookup(ctx context.Context, id string) ([32]byte, error) {
	return r[0].Lookup(ctx, id)
}
func (r ringLink) Unwrap() KeyRing { return r[0] }

func TestFileKeyRingOfValueWrappers(t *testing.T) {
	file := &FileKeyRing{}
	if got, ok := FileKeyRingOf(ringLink{ringLink{file}}); !ok || got != file {
		t.Fatal("could not locate wrapped file ring")
	}
	cycle := make(ringLink, 1)
	cycle[0] = cycle
	if got, ok := FileKeyRingOf(cycle); ok || got != nil {
		t.Fatal("cyclic wrapper resolved")
	}
	if got, ok := FileKeyRingOf((*FileKeyRing)(nil)); ok || got != nil {
		t.Fatal("typed nil reported as usable file key ring")
	}
}

type blockedRing struct {
	entered, resume chan struct{}
	calls           atomic.Int32
}

func (r *blockedRing) first() bool {
	if r.calls.Add(1) != 1 {
		return false
	}
	close(r.entered)
	<-r.resume
	return true
}
func (r *blockedRing) Active(context.Context) (string, [32]byte, error) {
	if r.first() {
		return "old", [32]byte{1}, nil
	}
	return "new", [32]byte{2}, nil
}
func (r *blockedRing) Lookup(context.Context, string) ([32]byte, error) {
	if r.first() {
		return [32]byte{1}, nil
	}
	return [32]byte{}, ErrKeyNotFound // old key has been retired, not reused
}

func TestInvalidationDuringLoad(t *testing.T) {
	for _, operation := range []string{"rotate active", "retire lookup"} {
		t.Run(operation, func(t *testing.T) {
			inner := &blockedRing{entered: make(chan struct{}), resume: make(chan struct{})}
			c, err := NewCachedKeyRing(inner, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close() })
			active := operation == "rotate active"
			read := func() (string, error) {
				if active {
					id, _, err := c.Active(t.Context())
					return id, err
				}
				_, err := c.Lookup(t.Context(), "old")
				return "", err
			}
			result := make(chan error, 1)
			go func() { _, err := read(); result <- err }()
			<-inner.entered
			c.Invalidate()
			checkNew := func() {
				t.Helper()
				id, err := read()
				if active && (err != nil || id != "new") || !active && !errors.Is(err, ErrKeyNotFound) {
					t.Errorf("unexpected result after invalidation: id=%q, err=%v", id, err)
				}
			}
			checkNew() // complete a post-invalidation read before releasing the old one
			close(inner.resume)
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			checkNew()
			if _, err := c.Lookup(t.Context(), "old"); !errors.Is(err, ErrKeyNotFound) {
				t.Fatal("pre-invalidation fill restored a retired lookup entry")
			}
		})
	}
}
