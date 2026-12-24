package cryptox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
)

const defaultEnvelopePrefix = "enc:v1"

// SecretBoxOption customizes SecretBox envelope encoding and AAD binding.
type SecretBoxOption func(*secretBoxConfig)

type secretBoxConfig struct {
	prefix       string
	legacyRawAAD bool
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

// WithLegacyRawAAD passes caller-supplied aad directly into GCM without
// prepending the envelope header (for byte-exact compatibility with legacy
// ledgers such as fastdash fd_mod_acme_ledger). New callers should keep the
// default (false).
func WithLegacyRawAAD() SecretBoxOption {
	return func(c *secretBoxConfig) {
		c.legacyRawAAD = true
	}
}

// SecretBox encrypts and authenticates payloads using versioned AES-256-GCM
// envelopes with explicit keyID selection and zero-downtime rotation.
type SecretBox struct {
	active       string
	prefix       string
	prefixParts  []string
	legacyRawAAD bool
	rawKeys      map[string][]byte
	keys         map[string]cipher.AEAD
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
	parts := strings.Split(cfg.prefix, ":")
	for _, p := range parts {
		if p == "" {
			return nil, errors.New("cryptox: invalid envelope prefix")
		}
	}

	b := &SecretBox{
		active:       activeKeyID,
		prefix:       cfg.prefix,
		prefixParts:  parts,
		legacyRawAAD: cfg.legacyRawAAD,
		rawKeys:      make(map[string][]byte, len(keys)),
		keys:         make(map[string]cipher.AEAD, len(keys)),
	}
	for id, key := range keys {
		if id == "" || strings.Contains(id, ":") || len(id) > 64 || len(key) != 32 {
			b.Close()
			return nil, errors.New("cryptox: invalid secretbox key")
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
		return nil, errors.New("cryptox: missing active secretbox key")
	}
	return b, nil
}

// ActiveKeyID returns the key identifier used by Seal.
func (b *SecretBox) ActiveKeyID() string {
	if b == nil {
		return ""
	}
	return b.active
}

// Close clears internal raw key copies and releases cipher references. The
// standard library does not expose a way to zeroize expanded cipher state.
// Call only after concurrent users of the box have drained.
func (b *SecretBox) Close() {
	if b == nil {
		return
	}
	for id, k := range b.rawKeys {
		clear(k)
		delete(b.rawKeys, id)
	}
	clear(b.keys)
}

func (b *SecretBox) effectiveAAD(header string, aad []byte) []byte {
	if b.legacyRawAAD {
		return aad
	}
	out := make([]byte, len(header)+len(aad))
	copy(out, header)
	copy(out[len(header):], aad)
	return out
}

// Seal encrypts plaintext under the active key and returns the encoded envelope.
func (b *SecretBox) Seal(plaintext, aad []byte) (string, error) {
	if b == nil || b.keys[b.active] == nil {
		return "", errors.New("cryptox: secretbox closed or uninitialized")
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
		return nil, errors.New("cryptox: secretbox closed or uninitialized")
	}
	keyID, header, encoded, err := b.parseEnvelope(envelope)
	if err != nil {
		return nil, err
	}
	gcm := b.keys[keyID]
	if gcm == nil {
		return nil, errors.New("cryptox: unknown secretbox key")
	}
	buf, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || len(buf) < gcm.NonceSize()+gcm.Overhead() || strings.ContainsAny(encoded, "\r\n") {
		return nil, errors.New("cryptox: invalid ciphertext")
	}
	plain, err := gcm.Open(nil, buf[:gcm.NonceSize()], buf[gcm.NonceSize():], b.effectiveAAD(header, aad))
	if err != nil {
		clear(plain)
		return nil, err
	}
	return plain, nil
}

// AuthenticateKeyID verifies the envelope's GCM tag under aad and returns its
// authenticated keyID without exposing plaintext.
func (b *SecretBox) AuthenticateKeyID(envelope string, aad []byte) (string, error) {
	keyID, _, _, err := b.parseEnvelope(envelope)
	if err != nil {
		return "", err
	}
	plain, err := b.Open(envelope, aad)
	if err != nil {
		return "", err
	}
	clear(plain)
	return keyID, nil
}

func (b *SecretBox) parseEnvelope(envelope string) (keyID, header, encoded string, err error) {
	if b == nil || len(b.keys) == 0 {
		return "", "", "", errors.New("cryptox: secretbox closed or uninitialized")
	}
	rest, ok := strings.CutPrefix(envelope, b.prefix+":")
	if !ok {
		return "", "", "", errors.New("cryptox: invalid envelope prefix")
	}
	keyID, encoded, ok = strings.Cut(rest, ":")
	if !ok || keyID == "" || encoded == "" {
		return "", "", "", errors.New("cryptox: invalid envelope format")
	}
	return keyID, b.prefix + ":" + keyID + ":", encoded, nil
}
