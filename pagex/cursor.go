package pagex

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"strings"
	"time"

	"github.com/fastabc/fastkit/cryptox"
)

var (
	// ErrInvalidCursor reports a malformed or tampered pagination cursor.
	ErrInvalidCursor = errors.New("pagex: invalid cursor")
	// ErrExpiredCursor reports a valid signed cursor past its expiration time.
	ErrExpiredCursor = errors.New("pagex: cursor expired")
)

// CursorCodec encodes opaque pagination cursors. When ring is nil, cursors are
// unsigned base64url payloads; when ring is non-nil, cursors carry an optional
// expiry timestamp and an HMAC-SHA256 signature bound to domain and binding.
type CursorCodec struct {
	ring   *cryptox.TokenRing
	domain string
	now    func() time.Time
}

// NewCursorCodec creates a CursorCodec. Pass a nil ring for unsigned seek cursors.
func NewCursorCodec(ring *cryptox.TokenRing, domain string) *CursorCodec {
	if domain == "" {
		domain = "pagex-cursor-v1"
	}
	return &CursorCodec{ring: ring, domain: domain, now: time.Now}
}

// Encode serializes payload with optional expiry ttl (0 = no expiry; negative
// values are invalid). Expiry has Unix-second precision and excludes the
// expiration instant. A nil codec selects unsigned mode. Encode binds
// the HMAC signature (if ring != nil) to binding (e.g. encoded filter/scope).
func (c *CursorCodec) Encode(payload, binding []byte, ttl time.Duration) (string, error) {
	if ttl < 0 {
		return "", ErrInvalidCursor
	}
	var exp int64
	if ttl > 0 {
		now := time.Now
		if c != nil && c.now != nil {
			now = c.now
		}
		exp = now().Add(ttl).Unix()
		if exp <= 0 {
			return "", ErrInvalidCursor
		}
	}
	raw := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint64(raw[:8], uint64(exp))
	copy(raw[8:], payload)
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	if c == nil || c.ring == nil {
		return encoded, nil
	}
	sig, err := c.ring.Sign(c.domain, framedCursorMessage(raw, binding))
	if err != nil {
		return "", err
	}
	return encoded + "~" + sig, nil
}

// Decode verifies the canonical cursor format, signature (when ring != nil),
// binding and expiry, returning the payload. Unsigned cursors are not an
// authorization or integrity boundary. Use ParseValues or another caller-side
// limit to bound externally supplied cursor lengths before decoding.
func (c *CursorCodec) Decode(token string, binding []byte) ([]byte, error) {
	if token == "" {
		return nil, ErrInvalidCursor
	}
	encoded, sig, hasSig := strings.Cut(token, "~")
	signed := c != nil && c.ring != nil
	if signed != hasSig || strings.ContainsAny(encoded, "\r\n") {
		return nil, ErrInvalidCursor
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || len(raw) < 8 {
		return nil, ErrInvalidCursor
	}
	if signed {
		if !c.ring.VerifySignature(c.domain, framedCursorMessage(raw, binding), sig) {
			return nil, ErrInvalidCursor
		}
	}
	exp := int64(binary.BigEndian.Uint64(raw[:8]))
	if exp < 0 {
		return nil, ErrInvalidCursor
	}
	if exp > 0 {
		now := time.Now
		if c != nil && c.now != nil {
			now = c.now
		}
		if now().Unix() >= exp {
			return nil, ErrExpiredCursor
		}
	}
	out := make([]byte, len(raw)-8)
	copy(out, raw[8:])
	return out, nil
}

func framedCursorMessage(raw, binding []byte) []byte {
	msg := make([]byte, 8+len(raw)+8+len(binding))
	binary.BigEndian.PutUint64(msg[:8], uint64(len(raw)))
	copy(msg[8:8+len(raw)], raw)
	off := 8 + len(raw)
	binary.BigEndian.PutUint64(msg[off:off+8], uint64(len(binding)))
	copy(msg[off+8:], binding)
	return msg
}
