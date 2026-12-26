package cryptox

import (
	"bytes"
	"encoding/base64"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
)

func TestSecretBoxRotationAndHeaderAAD(t *testing.T) {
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
	if _, err := b2.Open(env, []byte("ctx:wrong")); !errors.Is(err, ErrInvalidCiphertext) {
		t.Fatalf("AAD tamper = %v, want ErrInvalidCiphertext", err)
	}

	// Prefix is authenticated in AAD: re-labeling prefix must fail decryption.
	bPrefixed, err := NewSecretBox("k1", map[string][]byte{"k1": k1}, WithPrefix("custom:v2"))
	if err != nil {
		t.Fatal(err)
	}
	defer bPrefixed.Close()
	tamperedPrefix := strings.Replace(env, "enc:v1:", "custom:v2:", 1)
	if _, err := bPrefixed.Open(tamperedPrefix, []byte("ctx:1")); !errors.Is(err, ErrInvalidCiphertext) {
		t.Fatalf("prefix swap = %v, want ErrInvalidCiphertext", err)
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

func TestCryptoCanonicalAndInvalidArguments(t *testing.T) {
	t.Run("nil key inspector", func(t *testing.T) {
		var box *SecretBox
		if _, err := box.AuthenticateKeyID("fixture", nil); err == nil {
			t.Fatal("nil secretbox accepted")
		}
	})
	t.Run("noncanonical ciphertext", func(t *testing.T) {
		box, err := NewSecretBox("k1", map[string][]byte{"k1": bytes.Repeat([]byte{1}, 32)})
		if err != nil {
			t.Fatal(err)
		}
		defer box.Close()
		token, err := box.Seal([]byte("row"), nil)
		if err != nil {
			t.Fatal(err)
		}
		pos := len("enc:v1:k1:") + 2
		if _, err := box.Open(token[:pos]+"\n"+token[pos:], nil); err == nil {
			t.Fatal("noncanonical ciphertext spelling accepted")
		}
	})
	t.Run("noncanonical MAC", func(t *testing.T) {
		ring, err := NewTokenRing("key1", bytes.Repeat([]byte{1}, 32), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ring.Close()
		sig, err := ring.Sign("fixture", []byte("row"))
		if err != nil {
			t.Fatal(err)
		}
		alphabet := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
		idx := strings.IndexByte(alphabet, sig[len(sig)-1])
		// 32-byte HMAC encodes in 43 symbols; low two padding bits
		// must be zero. Alter them without changing decoded bytes.
		alias := sig[:len(sig)-1] + string(alphabet[idx|1])
		if !ring.VerifySignature("fixture", []byte("row"), sig) {
			t.Fatal("canonical signature rejected")
		}
		for _, malformed := range []string{alias, sig[:8] + "\n" + sig[8:]} {
			if ring.VerifySignature("fixture", []byte("row"), malformed) {
				t.Error("noncanonical MAC accepted")
			}
		}
	})
	t.Run("invalid key ID redaction", func(t *testing.T) {
		marker := "private-fixture+invalid!"
		if r, err := NewTokenRing(marker, bytes.Repeat([]byte{1}, 32), nil); r != nil || !errors.Is(err, ErrInvalidKeyConfig) || strings.Contains(err.Error(), marker) {
			t.Fatal("invalid active ID leaked in error")
		}
		if r, err := NewTokenRing("key", bytes.Repeat([]byte{1}, 32), map[string][]byte{marker: bytes.Repeat([]byte{2}, 32)}); r != nil || !errors.Is(err, ErrInvalidKeyConfig) || strings.Contains(err.Error(), marker) {
			t.Fatal("invalid prior ID leaked in error")
		}
	})
	t.Run("random length representation overflow", func(t *testing.T) {
		for _, generate := range []func(int) (string, error){RandomHex, RandomBase64URL} {
			if token, err := generate(math.MaxInt); token != "" || err == nil {
				t.Error("impossible encoded length accepted")
			}
		}
	})
}

func TestRandomBase64URL(t *testing.T) {
	for _, n := range []int{1, 2, 3, 16, 32, 65} {
		token, err := RandomBase64URL(n)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := base64.RawURLEncoding.Strict().DecodeString(token)
		if err != nil || len(decoded) != n || strings.ContainsAny(token, "=+/\r\n") || len(token) != base64.RawURLEncoding.EncodedLen(n) {
			t.Fatalf("invalid raw URL-base64 encoding of %d random bytes", n)
		}
	}
	for _, n := range []int{0, -1} {
		if token, err := RandomBase64URL(n); token != "" || err == nil {
			t.Fatalf("unexpected success for length %d", n)
		}
	}
	first, err := RandomBase64URL(32)
	if err != nil {
		t.Fatal(err)
	}
	second, err := RandomBase64URL(32)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("repeated 256-bit random token")
	}
}

func TestSecretBoxSentinelsAndConcurrentClose(t *testing.T) {
	k1 := bytes.Repeat([]byte{9}, 32)
	box, err := NewSecretBox("k1", map[string][]byte{"k1": k1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.Open("wrong:prefix:k1:abc", nil); !errors.Is(err, ErrInvalidEnvelope) {
		t.Fatalf("bad prefix err = %v, want ErrInvalidEnvelope", err)
	}
	env, err := box.Seal([]byte("payload"), []byte("aad"))
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				_, _ = box.Seal([]byte("x"), nil)
				_, _ = box.Open(env, []byte("aad"))
				_ = box.ActiveKeyID()
			}
		}()
	}
	box.Close()
	box.Close()
	wg.Wait()

	if _, err := box.Seal([]byte("x"), nil); !errors.Is(err, ErrSecretBoxClosed) {
		t.Fatalf("Seal after Close = %v, want ErrSecretBoxClosed", err)
	}
	if _, err := box.Open(env, []byte("aad")); !errors.Is(err, ErrSecretBoxClosed) {
		t.Fatalf("Open after Close = %v, want ErrSecretBoxClosed", err)
	}
	if box.ActiveKeyID() != "" {
		t.Fatalf("ActiveKeyID after Close = %q, want empty", box.ActiveKeyID())
	}
}
