package encrypted

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"sync"

	"github.com/fastabc/fastkit/cryptox"
)

const (
	// Binary envelope v2 layout:
	//   [4B magic "FKE2"][1B version=2][1B keyIDLen][keyID bytes][raw GCM nonce+ct+tag]
	// Eliminates base64 + JSON inflation while keeping v1 JSON read compatibility.
	binaryEnvelopeVer  = byte(2)
	binaryHeaderMinLen = 6
	maxAEADCacheSize   = 32
)

var binaryEnvelopeMagic = [4]byte{'F', 'K', 'E', '2'}

type cachedAEAD struct {
	fingerprint [sha256.Size]byte
	aead        cipher.AEAD
}

type aeadCache struct {
	mu      sync.RWMutex
	entries map[string]cachedAEAD
}

func newAEADCache() *aeadCache {
	return &aeadCache{entries: make(map[string]cachedAEAD)}
}

func (c *aeadCache) getOrBuild(keyID string, key [32]byte) (cipher.AEAD, error) {
	defer clear(key[:])
	if key == ([32]byte{}) {
		return nil, cryptox.ErrInvalidKeyMaterial
	}
	fp := sha256.Sum256(key[:])
	if c != nil {
		c.mu.RLock()
		if ent, ok := c.entries[keyID]; ok && ent.fingerprint == fp {
			c.mu.RUnlock()
			return ent.aead, nil
		}
		c.mu.RUnlock()
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	if c != nil {
		c.mu.Lock()
		if len(c.entries) >= maxAEADCacheSize {
			clear(c.entries)
		}
		c.entries[keyID] = cachedAEAD{fingerprint: fp, aead: aead}
		c.mu.Unlock()
	}
	return aead, nil
}

func (c *aeadCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

func encodeBinaryEnvelope(keyID string, ct []byte) ([]byte, error) {
	if len(keyID) == 0 || len(keyID) > 255 {
		return nil, cryptox.ErrInvalidKeyID
	}
	buf := make([]byte, binaryHeaderMinLen+len(keyID)+len(ct))
	copy(buf[0:4], binaryEnvelopeMagic[:])
	buf[4] = binaryEnvelopeVer
	buf[5] = byte(len(keyID))
	copy(buf[6:6+len(keyID)], keyID)
	copy(buf[6+len(keyID):], ct)
	return buf, nil
}

// decodeEnvelope parses either binary FKE2 (preferred) or legacy JSON v1
// ("fastkit.objstore.v1"). isEnvelope reports whether raw carried a recognized
// encrypted envelope marker (even if malformed, so AllowPlaintextRead fails closed).
func decodeEnvelope(raw []byte) (keyID string, ct []byte, isEnvelope bool, err error) {
	if len(raw) >= 4 && bytes.Equal(raw[:4], binaryEnvelopeMagic[:]) {
		if len(raw) < binaryHeaderMinLen || raw[4] != binaryEnvelopeVer {
			return "", nil, true, ErrInvalidCiphertext
		}
		kidLen := int(raw[5])
		if kidLen == 0 || len(raw) <= binaryHeaderMinLen+kidLen {
			return "", nil, true, ErrInvalidCiphertext
		}
		kid := string(raw[binaryHeaderMinLen : binaryHeaderMinLen+kidLen])
		if !cryptox.ValidKeyID(kid) {
			return "", nil, true, ErrInvalidCiphertext
		}
		return kid, raw[binaryHeaderMinLen+kidLen:], true, nil
	}

	// Fast check before invoking JSON unmarshal on arbitrary payloads.
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", nil, false, nil
	}
	var env envelope
	if !parseLegacyEnvelope(trimmed, &env) {
		return "", nil, false, nil
	}
	if env.Version != envelopeVersion || !cryptox.ValidKeyID(env.KeyID) || env.Ciphertext == "" {
		return "", nil, true, ErrInvalidCiphertext
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(env.Ciphertext)
	if err != nil {
		return "", nil, true, ErrInvalidCiphertext
	}
	return env.KeyID, decoded, true, nil
}

func parseLegacyEnvelope(trimmed []byte, env *envelope) bool {
	return json.Unmarshal(trimmed, env) == nil && env.Marker == envelopeMarker
}
