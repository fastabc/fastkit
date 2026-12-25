package cryptox

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
	defer ring.Close()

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
	defer master.Close()

	appRing, err := NewDomainKeyRing(master, "cluster-a", "fastmesh.appconfig.v1")
	if err != nil {
		t.Fatal(err)
	}
	certRing, err := NewDomainKeyRing(master, "cluster-a", "fastmesh.certdist.v1")
	if err != nil {
		t.Fatal(err)
	}
	otherCluster, err := NewDomainKeyRing(master, "cluster-b", "fastmesh.appconfig.v1")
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
