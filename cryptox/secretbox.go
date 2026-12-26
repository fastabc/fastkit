package cryptox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
)

const defaultEnvelopePrefix = "enc:v1"

var (
	// ErrSecretBoxClosed reports operations on a nil or closed SecretBox.
	ErrSecretBoxClosed = errors.New("cryptox: secretbox closed or uninitialized")
	// ErrInvalidEnvelope reports a malformed SecretBox envelope prefix or structure.
	ErrInvalidEnvelope = errors.New("cryptox: invalid secretbox envelope")
	// ErrInvalidCiphertext reports malformed or unauthenticated SecretBox ciphertext.
	ErrInvalidCiphertext = errors.New("cryptox: invalid ciphertext")
)

// SecretBoxOption customizes SecretBox envelope encoding and AAD binding.
type SecretBoxOption func(*secretBoxConfig)

type secretBoxConfig struct {
	prefix string
}

// WithPrefix overrides the envelope prefix (default "enc:v1").
// Format: "<prefix>:<keyID>:<base64url-nopad>".
func WithPrefix(prefix string) SecretBoxOption {
	return func(c *secretBoxConfig) {
		if p := strings.TrimSpace(prefix); p != "" {
			c.prefix = p
		}
	}
}

// SecretBox encrypts and authenticates payloads using versioned AES-256-GCM
// envelopes with explicit keyID selection and zero-downtime rotation.
type SecretBox struct {
	mu      sync.RWMutex
	closed  bool
	active  string
	prefix  string
	rawKeys map[string][]byte
	keys    map[string]cipher.AEAD
}

// NewSecretBox constructs a SecretBox holding internal copies of all 32-byte keys.
// Call Close() when finished to zeroize copied key material.
func NewSecretBox(activeKeyID string, keys map[string][]byte, opts ...SecretBoxOption) (*SecretBox, error) {
	cfg := secretBoxConfig{prefix: defaultEnvelopePrefix}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	for _, p := range strings.Split(cfg.prefix, ":") {
		if p == "" {
			return nil, fmt.Errorf("%w: invalid envelope prefix", ErrInvalidKeyConfig)
		}
	}

	b := &SecretBox{
		active:  activeKeyID,
		prefix:  cfg.prefix,
		rawKeys: make(map[string][]byte, len(keys)),
		keys:    make(map[string]cipher.AEAD, len(keys)),
	}
	for id, key := range keys {
		if id == "" || strings.Contains(id, ":") || len(id) > 64 || len(key) != 32 {
			b.Close()
			return nil, fmt.Errorf("%w: invalid secretbox key", ErrInvalidKeyConfig)
		}
		dup := make([]byte, 32)
		copy(dup, key)
		block, err := aes.NewCipher(dup)
		if err != nil {
			clear(dup)
			b.Close()
			return nil, err
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			clear(dup)
			b.Close()
			return nil, err
		}
		b.rawKeys[id] = dup
		b.keys[id] = gcm
	}
	if b.keys[activeKeyID] == nil {
		b.Close()
		return nil, fmt.Errorf("%w: missing active secretbox key", ErrInvalidKeyConfig)
	}
	return b, nil
}

// ActiveKeyID returns the key identifier used by Seal.
func (b *SecretBox) ActiveKeyID() string {
	if b == nil {
		return ""
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return ""
	}
	return b.active
}

// Close clears internal raw key copies and releases cipher references. The
// standard library does not expose a way to zeroize expanded cipher state.
// Safe for concurrent calls and idempotent.
func (b *SecretBox) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for id, k := range b.rawKeys {
		clear(k)
		delete(b.rawKeys, id)
	}
	clear(b.keys)
	b.active = ""
}

func (b *SecretBox) effectiveAAD(header string, aad []byte) []byte {
	out := make([]byte, len(header)+len(aad))
	copy(out, header)
	copy(out[len(header):], aad)
	return out
}

// Seal encrypts plaintext under the active key and returns the encoded envelope.
func (b *SecretBox) Seal(plaintext, aad []byte) (string, error) {
	if b == nil {
		return "", ErrSecretBoxClosed
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed || b.keys[b.active] == nil {
		return "", ErrSecretBoxClosed
	}
	header := b.prefix + ":" + b.active + ":"
	gcm := b.keys[b.active]
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	buf := gcm.Seal(nonce, nonce, plaintext, b.effectiveAAD(header, aad))
	return header + base64.RawURLEncoding.EncodeToString(buf), nil
}

// Open authenticates and decrypts envelope using the exact keyID encoded in it.
func (b *SecretBox) Open(envelope string, aad []byte) ([]byte, error) {
	if b == nil {
		return nil, ErrSecretBoxClosed
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.openLocked(envelope, aad)
}

func (b *SecretBox) openLocked(envelope string, aad []byte) ([]byte, error) {
	if b.closed || len(b.keys) == 0 {
		return nil, ErrSecretBoxClosed
	}
	keyID, header, encoded, err := b.parseEnvelopeLocked(envelope)
	if err != nil {
		return nil, err
	}
	gcm := b.keys[keyID]
	if gcm == nil {
		return nil, ErrUnknownKeyID
	}
	buf, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || len(buf) < gcm.NonceSize()+gcm.Overhead() || strings.ContainsAny(encoded, "\r\n") {
		return nil, ErrInvalidCiphertext
	}
	plain, err := gcm.Open(nil, buf[:gcm.NonceSize()], buf[gcm.NonceSize():], b.effectiveAAD(header, aad))
	if err != nil {
		clear(plain)
		return nil, fmt.Errorf("%w: %v", ErrInvalidCiphertext, err)
	}
	return plain, nil
}

// AuthenticateKeyID verifies the envelope's GCM tag under aad and returns its
// authenticated keyID without exposing plaintext.
func (b *SecretBox) AuthenticateKeyID(envelope string, aad []byte) (string, error) {
	if b == nil {
		return "", ErrSecretBoxClosed
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	keyID, _, _, err := b.parseEnvelopeLocked(envelope)
	if err != nil {
		return "", err
	}
	plain, err := b.openLocked(envelope, aad)
	if err != nil {
		return "", err
	}
	clear(plain)
	return keyID, nil
}

func (b *SecretBox) parseEnvelopeLocked(envelope string) (keyID, header, encoded string, err error) {
	if b.closed || len(b.keys) == 0 {
		return "", "", "", ErrSecretBoxClosed
	}
	rest, ok := strings.CutPrefix(envelope, b.prefix+":")
	if !ok {
		return "", "", "", ErrInvalidEnvelope
	}
	keyID, encoded, ok = strings.Cut(rest, ":")
	if !ok || keyID == "" || encoded == "" {
		return "", "", "", ErrInvalidEnvelope
	}
	return keyID, b.prefix + ":" + keyID + ":", encoded, nil
}
