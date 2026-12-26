package tlsstore

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestStrictPresentedChainAndSlotCAS(t *testing.T) {
	f := newServingFixture(t)
	one, key1 := f.pair(t, 3, "control.test", x509.ExtKeyUsageServerAuth)
	two, key2 := f.pair(t, 4, "control.test", x509.ExtKeyUsageServerAuth)
	three, key3 := f.pair(t, 5, "control.test", x509.ExtKeyUsageServerAuth)
	a, e := ParseKeyPairStrict(one, key1)
	if e != nil {
		t.Fatal(e)
	}
	b, e := ParseKeyPairStrict(two, key2)
	if e != nil {
		t.Fatal(e)
	}
	c, e := ParseKeyPairStrict(three, key3)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = ParseKeyPairStrict(append([]byte("garbage"), one...), key1); e == nil {
		t.Fatal("PEM prefix accepted")
	}
	if _, e = ParseKeyPairStrict(one, append(bytes.Clone(key1), key2...)); e == nil {
		t.Fatal("multiple private keys accepted")
	}
	if _, e = ParseTrustRoots(one); e == nil {
		t.Fatal("leaf allowed as CA bundle")
	}
	extra := a
	extra.Certificate = append(append([][]byte(nil), a.Certificate...), a.Certificate[1])
	if _, e = VerifyPair(&extra, VerifyPolicy{ServerName: "control.test", TrustRoots: f.trust, Now: f.now, RequirePresentedChain: true}); e == nil {
		t.Fatal("redundant chain accepted")
	}
	now := f.now
	slot, e := NewSlot(&a, SlotOptions{StrictVerify: true, ExpectedDNSNames: []string{"control.test"}, Now: func() time.Time { return now }})
	if e != nil {
		t.Fatal(e)
	}
	// A forged Leaf must not stand in for the actual certificate DER.
	forged := b
	forged.Leaf = a.Leaf
	rb, e := slot.SwapVerified(&forged)
	if e != nil {
		t.Fatal(e)
	}
	if slot.Load().Leaf.SerialNumber.Int64() != 4 {
		t.Fatal("forged caller Leaf adopted")
	}
	rc, e := slot.SwapVerified(&c)
	if e != nil {
		t.Fatal(e)
	}
	rb()
	if slot.Load().Leaf.SerialNumber.Int64() != 5 {
		t.Fatal("stale rollback changed new version")
	}
	rc()
	rc()
	if slot.Load().Leaf.SerialNumber.Int64() != 4 {
		t.Fatal("rollback is not one-time")
	}
	now = f.inter.NotAfter
	if slot.Load() != nil {
		t.Fatal("slot served after intermediate expired")
	}
}

func TestLiteralWildcardAndKeyMismatch(t *testing.T) {
	f := newServingFixture(t)
	cert, key := f.pair(t, 8, "*.control.test", x509.ExtKeyUsageServerAuth)
	p, e := ParseKeyPairStrict(cert, key)
	if e != nil {
		t.Fatal(e)
	}
	v, e := VerifyPair(&p, VerifyPolicy{ExactDNSName: "*.control.test", TrustRoots: f.trust, Now: f.now, RequirePresentedChain: true})
	if e != nil || v.NotAfter != f.inter.NotAfter {
		t.Fatalf("wildcard exact proof: %+v %v", v, e)
	}
	if _, e = VerifyPair(&p, VerifyPolicy{ExactDNSName: "a.control.test", TrustRoots: f.trust, Now: f.now}); e == nil {
		t.Fatal("wildcard substituted for literal")
	}
	other, k := f.pair(t, 9, "a.control.test", x509.ExtKeyUsageServerAuth)
	q, e := ParseKeyPairStrict(other, k)
	if e != nil {
		t.Fatal(e)
	}
	bad := p
	bad.PrivateKey = q.PrivateKey
	if _, _, e = PresentedValidity(&bad, f.now); e == nil {
		t.Fatal("unmatched signer accepted")
	}
	rootPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.ca.Raw})
	if _, e = ParseTrustRoots(rootPEM); e != nil {
		t.Fatal(e)
	}
}

func TestPresentedValidityRecoveryBounds(t *testing.T) {
	f := newServingFixture(t)
	raw, key := f.pair(t, 71, "control.test", x509.ExtKeyUsageServerAuth)
	pair, err := ParseKeyPairStrict(raw, key)
	if err != nil {
		t.Fatal(err)
	}
	b, e, err := PresentedValidity(&pair, f.now)
	if err != nil {
		t.Fatal(err)
	}
	for _, now := range []time.Time{b.Add(-time.Second), e} {
		gotB, gotE, err := PresentedValidity(&pair, now)
		if !errors.Is(err, ErrPresentedValidityWindow) || !gotB.Equal(b) || !gotE.Equal(e) {
			t.Fatalf("lost recovery bounds: %s %s %v", gotB, gotE, err)
		}
	}
	// A well-formed, correctly signed pair with disjoint certificate
	// windows is structurally unusable; it is not an expired good pair.
	tmpl := *pair.Leaf
	tmpl.NotBefore = f.inter.NotAfter
	tmpl.NotAfter = tmpl.NotBefore.Add(time.Hour)
	leaf := issueServingFixture(t, &tmpl, f.inter, pair.Leaf.PublicKey.(ed25519.PublicKey), f.issuer)
	disjoint := pair
	disjoint.Certificate = [][]byte{leaf.Raw, f.inter.Raw}
	if begin, end, err := PresentedValidity(&disjoint, f.now); err == nil || errors.Is(err, ErrPresentedValidityWindow) || !begin.IsZero() || !end.IsZero() {
		t.Fatal("disjoint validity windows classified as recoverable")
	}
	for _, now := range []time.Time{{}, e} {
		bad := pair
		if !now.IsZero() {
			bad.PrivateKey = nil
		}
		gotB, gotE, err := PresentedValidity(&bad, now)
		if err == nil || errors.Is(err, ErrPresentedValidityWindow) || !gotB.IsZero() || !gotE.IsZero() {
			t.Fatal("invalid material or zero time classified as recoverable")
		}
	}
}

func TestVerifyPairClientUsagePolicy(t *testing.T) {
	f := newServingFixture(t)
	raw, key := f.pair(t, 75, "client.test", x509.ExtKeyUsageClientAuth)
	pair, err := ParseKeyPairStrict(raw, key)
	if err != nil {
		t.Fatal(err)
	}
	policy := VerifyPolicy{Usage: x509.ExtKeyUsageClientAuth, TrustRoots: f.trust, Now: f.now}
	if _, err := VerifyPair(&pair, policy); err != nil {
		t.Fatalf("client verification without DNS binding: %v", err)
	}
	policy.AllowAnyServerName = true
	if _, err := VerifyPair(&pair, policy); err == nil {
		t.Fatal("server-only option should be rejected for client usage")
	}
}

func TestVerifyPairWildcardLengthBoundary(t *testing.T) {
	f := newServingFixture(t)
	// The longest permitted wildcard (253 bytes including the wildcard).
	name := "*." + strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("b", 59)
	raw, key := f.pair(t, 76, name, x509.ExtKeyUsageServerAuth)
	pair, err := ParseKeyPairStrict(raw, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPair(&pair, VerifyPolicy{ExactDNSName: name, TrustRoots: f.trust, Now: f.now}); err != nil {
		t.Fatalf("legitimate 253-byte literal wildcard: %v", err)
	}
	if literalDNSName(name + "a") {
		t.Fatal("wildcard marker must count toward the DNS name length")
	}
}

func TestPresentedValidityRejectsUninitializedSigner(t *testing.T) {
	f := newServingFixture(t)
	raw, key := f.pair(t, 77, "control.test", x509.ExtKeyUsageServerAuth)
	pair, err := ParseKeyPairStrict(raw, key)
	if err != nil {
		t.Fatal(err)
	}
	var unset ed25519.PrivateKey
	for _, signer := range []any{unset, &unset} {
		pair.PrivateKey = signer
		begin, end, err := PresentedValidity(&pair, f.now)
		if err == nil || !begin.IsZero() || !end.IsZero() || errors.Is(err, ErrPresentedValidityWindow) {
			t.Fatal("uninitialized signer must return a structural error")
		}
	}
}
