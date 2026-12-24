package cryptox

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// MinSigningKeyBytes is the minimum secret key length accepted by TokenRing.
	MinSigningKeyBytes = 32
	// MaxPreviousSigningKeys bounds how many retired verification keys remain active.
	MaxPreviousSigningKeys = 16

	tokenSecretBytes = 24
	tokenSecretHex   = tokenSecretBytes * 2 // 48 hex chars (192 bits of entropy)
	tokenMACDomain   = "fastkit-cryptox-token-v1"
	sigMACDomain     = "fastkit-cryptox-sig-v1"
)

var (
	ErrInvalidKeyConfig = errors.New("cryptox: invalid token ring key configuration")
	ErrInvalidToken     = errors.New("cryptox: invalid token")
	ErrUnknownKeyID     = errors.New("cryptox: unknown signing key ID")

	keyIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
)

// TokenRing issues and verifies domain-separated opaque tokens and HMAC-SHA256
// signatures with explicit keyID lookup (never trial-verifying across keys).
type TokenRing struct {
	activeID string
	keys     map[string][]byte
}

// NewTokenRing builds an immutable TokenRing copying all supplied secrets.
func NewTokenRing(activeKeyID string, activeSecret []byte, previousKeys map[string][]byte) (*TokenRing, error) {
	if !keyIDPattern.MatchString(activeKeyID) {
		return nil, fmt.Errorf("%w: invalid active key ID", ErrInvalidKeyConfig)
	}
	if len(activeSecret) < MinSigningKeyBytes {
		return nil, fmt.Errorf("%w: active secret must be at least %d bytes", ErrInvalidKeyConfig, MinSigningKeyBytes)
	}
	if len(previousKeys) > MaxPreviousSigningKeys {
		return nil, fmt.Errorf("%w: too many previous keys (%d > %d)", ErrInvalidKeyConfig, len(previousKeys), MaxPreviousSigningKeys)
	}

	// Validate the complete key set before allocating secret copies.
	for id, sec := range previousKeys {
		if !keyIDPattern.MatchString(id) {
			return nil, fmt.Errorf("%w: invalid previous key ID", ErrInvalidKeyConfig)
		}
		if id == activeKeyID {
			return nil, fmt.Errorf("%w: duplicate key ID", ErrInvalidKeyConfig)
		}
		if len(sec) < MinSigningKeyBytes {
			return nil, fmt.Errorf("%w: previous key must be at least %d bytes", ErrInvalidKeyConfig, MinSigningKeyBytes)
		}
	}
	keys := make(map[string][]byte, 1+len(previousKeys))
	keys[activeKeyID] = append([]byte(nil), activeSecret...)
	for id, sec := range previousKeys {
		keys[id] = append([]byte(nil), sec...)
	}
	return &TokenRing{activeID: activeKeyID, keys: keys}, nil
}

// Close zeroizes copied signing key bytes. Call only after concurrent users
// of the ring have drained.
func (r *TokenRing) Close() {
	if r == nil {
		return
	}
	for id, k := range r.keys {
		clear(k)
		delete(r.keys, id)
	}
}

// Domain constructs an unambiguous length-prefixed domain separation string.
func Domain(parts ...string) string {
	var b strings.Builder
	for i, part := range parts {
		if i > 0 {
			b.WriteByte(';')
		}
		b.WriteString(strconv.Itoa(len(part)))
		b.WriteByte(':')
		b.WriteString(part)
	}
	return b.String()
}

func (r *TokenRing) ActiveKeyID() string {
	if r == nil {
		return ""
	}
	return r.activeID
}

func (r *TokenRing) HasKey(keyID string) bool {
	if r == nil {
		return false
	}
	_, ok := r.keys[keyID]
	return ok
}

func (r *TokenRing) KeyIDs() []string {
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.keys))
	for id := range r.keys {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// Issue mints `<prefix><activeKeyID>.<48-hex-random>` and its HMAC-SHA256 digest.
func (r *TokenRing) Issue(prefix, domain string) (raw, digest string, err error) {
	if r == nil || len(r.keys) == 0 {
		return "", "", ErrInvalidKeyConfig
	}
	if err := validatePrefixAndDomain(prefix, domain); err != nil {
		return "", "", err
	}
	var secret [tokenSecretBytes]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", "", err
	}
	raw = prefix + r.activeID + "." + hex.EncodeToString(secret[:])
	clear(secret[:])
	digest = computeHMAC(r.keys[r.activeID], tokenMACDomain, domain, []byte(raw))
	return raw, digest, nil
}

// Hash validates token format and computes its digest using the exact keyID.
func (r *TokenRing) Hash(prefix, domain, raw string) (string, error) {
	if r == nil || len(r.keys) == 0 {
		return "", ErrInvalidKeyConfig
	}
	if err := validatePrefixAndDomain(prefix, domain); err != nil {
		return "", err
	}
	id, ok := ExtractKeyID(prefix, raw)
	if !ok {
		return "", ErrInvalidToken
	}
	key, known := r.keys[id]
	if !known {
		return "", ErrUnknownKeyID
	}
	return computeHMAC(key, tokenMACDomain, domain, []byte(raw)), nil
}

// VerifyDigest verifies raw against expectedDigest in constant time.
func (r *TokenRing) VerifyDigest(prefix, domain, raw, expectedDigest string) bool {
	if len(expectedDigest) != sha256.Size*2 {
		return false
	}
	got, err := r.Hash(prefix, domain, raw)
	if err != nil {
		return false
	}
	return ConstantTimeEqual(got, expectedDigest)
}

// ExtractKeyID parses the public keyID from a token matching prefix.
func ExtractKeyID(prefix, raw string) (string, bool) {
	encoded, ok := strings.CutPrefix(raw, prefix)
	if !ok {
		return "", false
	}
	id, secret, hasDot := strings.Cut(encoded, ".")
	if !hasDot || !keyIDPattern.MatchString(id) || !isLowerHex48(secret) {
		return "", false
	}
	return id, true
}

// Sign computes `<activeKeyID>.<rawBase64URL(mac)>` over payload.
func (r *TokenRing) Sign(domain string, payload []byte) (string, error) {
	if r == nil || len(r.keys) == 0 {
		return "", ErrInvalidKeyConfig
	}
	if domain == "" {
		return "", fmt.Errorf("%w: domain is required", ErrInvalidToken)
	}
	macBytes := computeRawHMAC(r.keys[r.activeID], sigMACDomain, domain, payload)
	return r.activeID + "." + base64.RawURLEncoding.EncodeToString(macBytes), nil
}

// VerifySignature verifies sig using its embedded keyID in constant time.
func (r *TokenRing) VerifySignature(domain string, payload []byte, sig string) bool {
	if r == nil || domain == "" {
		return false
	}
	id, encodedMAC, hasDot := strings.Cut(sig, ".")
	if !hasDot || !keyIDPattern.MatchString(id) || len(encodedMAC) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return false
	}
	key, known := r.keys[id]
	if !known {
		return false
	}
	gotMAC, err := base64.RawURLEncoding.Strict().DecodeString(encodedMAC)
	if err != nil || len(gotMAC) != sha256.Size {
		return false
	}
	wantMAC := computeRawHMAC(key, sigMACDomain, domain, payload)
	return subtle.ConstantTimeCompare(gotMAC, wantMAC) == 1
}

func validatePrefixAndDomain(prefix, domain string) error {
	if prefix == "" {
		return fmt.Errorf("%w: prefix is required", ErrInvalidToken)
	}
	for i := range len(prefix) {
		if prefix[i] <= 0x20 || prefix[i] >= 0x7f {
			return fmt.Errorf("%w: invalid character in prefix", ErrInvalidToken)
		}
	}
	if domain == "" {
		return fmt.Errorf("%w: domain is required", ErrInvalidToken)
	}
	return nil
}

func isLowerHex48(s string) bool {
	if len(s) != tokenSecretHex {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func computeHMAC(key []byte, purpose, domain string, data []byte) string {
	return hex.EncodeToString(computeRawHMAC(key, purpose, domain, data))
}

func computeRawHMAC(key []byte, purpose, domain string, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	writeFramed(mac, []byte(purpose))
	writeFramed(mac, []byte(domain))
	writeFramed(mac, data)
	return mac.Sum(nil)
}

func writeFramed(h interface{ Write([]byte) (int, error) }, b []byte) {
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(b)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write(b)
}
