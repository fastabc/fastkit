package cryptox

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestSecretBoxRotationAndLegacyAAD(t *testing.T) {
	k1 := bytes.Repeat([]byte{1}, 32)
	k2 := bytes.Repeat([]byte{2}, 32)
	b1, err := NewSecretBox("k1", map[string][]byte{"k1": k1})
	if err != nil {
		t.Fatal(err)
	}
	defer b1.Close()
	env, err := b1.Seal([]byte("secret-payload"), []byte("ctx:1"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(env, "enc:v1:k1:") {
		t.Fatalf("unexpected envelope format: %q", env)
	}

	// Rotate to k2 while keeping k1 for decryption.
	b2, err := NewSecretBox("k2", map[string][]byte{"k1": k1, "k2": k2})
	if err != nil {
		t.Fatal(err)
	}
	defer b2.Close()
	plain, err := b2.Open(env, []byte("ctx:1"))
	if err != nil || string(plain) != "secret-payload" {
		t.Fatalf("Open rotated = (%q, %v)", plain, err)
	}
	if id, err := b2.AuthenticateKeyID(env, []byte("ctx:1")); err != nil || id != "k1" {
		t.Fatalf("AuthenticateKeyID = (%q, %v)", id, err)
	}
	if _, err := b2.Open(env, []byte("ctx:wrong")); err == nil {
		t.Fatal("AAD tamper must fail")
	}

	// Legacy raw AAD mode matches exact caller AAD bytes.
	leg, err := NewSecretBox("k1", map[string][]byte{"k1": k1}, WithLegacyRawAAD())
	if err != nil {
		t.Fatal(err)
	}
	defer leg.Close()
	legacyEnv, err := leg.Seal([]byte("acme-key"), []byte("fd_mod_acme_ledger/8:accounts/a1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b1.Open(legacyEnv, []byte("fd_mod_acme_ledger/8:accounts/a1")); err == nil {
		t.Fatal("modern and legacy AAD modes must not cross-decrypt")
	}
	got, err := leg.Open(legacyEnv, []byte("fd_mod_acme_ledger/8:accounts/a1"))
	if err != nil || string(got) != "acme-key" {
		t.Fatalf("legacy Open = (%q, %v)", got, err)
	}
}

func TestTokenRingAndHelpers(t *testing.T) {
	s1 := bytes.Repeat([]byte{0xaa}, 32)
	s2 := bytes.Repeat([]byte{0xbb}, 32)
	r1, err := NewTokenRing("v1", s1, nil)
	if err != nil {
		t.Fatal(err)
	}
	dom := Domain("realm", "sys", "session")
	raw, digest, err := r1.Issue("fk_", dom)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := NewTokenRing("v2", s2, map[string][]byte{"v1": s1})
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if !r2.VerifyDigest("fk_", dom, raw, digest) {
		t.Fatal("rotated TokenRing failed to verify v1 token")
	}
	if r2.VerifyDigest("fk_", Domain("realm", "other", "session"), raw, digest) {
		t.Fatal("cross-domain token must fail")
	}
	if _, err := r1.Hash("fk_", dom, "fk_unknown."+strings.Repeat("a", 48)); !errors.Is(err, ErrUnknownKeyID) {
		t.Fatalf("expected ErrUnknownKeyID, got %v", err)
	}
	sig, err := r2.Sign("cursor", []byte("payload"))
	if err != nil || !r2.VerifySignature("cursor", []byte("payload"), sig) {
		t.Fatalf("signature verify failed: %v", err)
	}
	id, err := RandomID("req_")
	if err != nil || !strings.HasPrefix(id, "req_") || len(id) != 36 {
		t.Fatalf("RandomID = (%q, %v)", id, err)
	}
	if RedactSecret("supersecret") != "[REDACTED]" || RedactSecret("") != "" {
		t.Fatal("RedactSecret mismatch")
	}
}
