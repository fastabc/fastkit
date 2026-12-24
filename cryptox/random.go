package cryptox

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math"
)

// RandomHex returns n cryptographically random bytes encoded as lowercase hex.
// n is a positive, trusted byte count; callers must bound it to their available
// memory and requested entropy. Temporary raw and encoded buffers are cleared.
func RandomHex(n int) (string, error) {
	if n <= 0 {
		return "", errors.New("cryptox: byte length must be positive")
	}
	if n > math.MaxInt/2 {
		return "", errors.New("cryptox: encoded length overflows int")
	}
	b := make([]byte, n)
	defer clear(b)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	encoded := make([]byte, hex.EncodedLen(n))
	hex.Encode(encoded, b)
	out := string(encoded)
	clear(encoded)
	return out, nil
}

// RandomBase64URL returns n cryptographically random bytes encoded as unpadded
// base64url. n is a positive, trusted byte count, not a character count;
// callers must bound it to available memory and requested entropy. The
// temporary raw and encoded byte buffers are cleared; the returned string
// remains in memory and must be handled as a secret by its caller.
func RandomBase64URL(n int) (string, error) {
	if n <= 0 {
		return "", errors.New("cryptox: byte length must be positive")
	}
	// ceil(4*n/3) must fit int; compute the bound without overflow.
	if n > (math.MaxInt/4)*3+(math.MaxInt%4)*3/4 {
		return "", errors.New("cryptox: encoded length overflows int")
	}
	b := make([]byte, n)
	defer clear(b)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	encoded := make([]byte, base64.RawURLEncoding.EncodedLen(n))
	base64.RawURLEncoding.Encode(encoded, b)
	out := string(encoded)
	clear(encoded)
	return out, nil
}

// RandomID returns a 128-bit cryptographically random identifier optionally
// prefixed with prefix.
func RandomID(prefix string) (string, error) {
	h, err := RandomHex(16)
	if err != nil {
		return "", err
	}
	return prefix + h, nil
}

// ConstantTimeEqual compares two strings in constant time when their lengths match.
func ConstantTimeEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// RedactSecret returns an empty string for empty inputs and a constant mask
// otherwise so secret length and contents are never leaked to logs.
func RedactSecret(s string) string {
	if s == "" {
		return ""
	}
	return "[REDACTED]"
}
