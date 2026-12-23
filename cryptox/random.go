package cryptox

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
)

// RandomHex returns n cryptographically random bytes encoded as lowercase hex.
func RandomHex(n int) (string, error) {
	if n <= 0 {
		return "", errors.New("cryptox: byte length must be positive")
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := hex.EncodeToString(b)
	clear(b)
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
