package cryptox

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"strings"

	"github.com/fastabc/fastkit/fsx"
)

const maxKey32FileBytes = 128

// DecodeKey32 decodes a 32-byte symmetric key from either 32 raw bytes or a
// hex (64 chars), standard base64 (44 chars), or unpadded base64/base64url
// (43 chars) text representation. All-zero keys are rejected with
// ErrInvalidKeyMaterial.
func DecodeKey32(raw []byte) ([32]byte, error) {
	var key [32]byte
	if len(raw) == len(key) {
		copy(key[:], raw)
		if key == ([32]byte{}) {
			return [32]byte{}, ErrInvalidKeyMaterial
		}
		return key, nil
	}
	return parseKey32Bytes(bytes.TrimSpace(raw))
}

// ParseKey32String parses a hex (64 chars) or base64/base64url (43-44 chars)
// encoded 32-byte symmetric key suitable for env vars and config values.
// Raw secret text is never echoed in errors.
func ParseKey32String(s string) ([32]byte, error) {
	buf := []byte(strings.TrimSpace(s))
	defer clear(buf)
	return parseKey32Bytes(buf)
}

func parseKey32Bytes(trimmed []byte) ([32]byte, error) {
	var (
		key [32]byte
		out []byte
		n   int
		err error
	)
	switch len(trimmed) {
	case 64:
		out = make([]byte, 32)
		n, err = hex.Decode(out, trimmed)
	case 43:
		out, n, err = decodeBase64Key(trimmed, base64.RawURLEncoding, base64.RawStdEncoding)
	case 44:
		out, n, err = decodeBase64Key(trimmed, base64.StdEncoding, base64.URLEncoding)
	default:
		return [32]byte{}, ErrInvalidKeyMaterial
	}
	defer clear(out)
	if err != nil || n != len(key) {
		return [32]byte{}, ErrInvalidKeyMaterial
	}
	copy(key[:], out[:len(key)])
	if key == ([32]byte{}) {
		return [32]byte{}, ErrInvalidKeyMaterial
	}
	return key, nil
}

func decodeBase64Key(src []byte, primary, fallback *base64.Encoding) ([]byte, int, error) {
	out := make([]byte, primary.DecodedLen(len(src)))
	n, err := primary.Decode(out, src)
	if err == nil && n == 32 {
		return out, n, nil
	}
	clear(out)
	n, err = fallback.Decode(out, src)
	return out, n, err
}

// ReadKey32File reads and decodes a 32-byte key from an owner-only (0400/0600),
// current-user-owned regular file via fsx.ReadProtectedFile, zeroizing buffers.
func ReadKey32File(path string) ([32]byte, error) {
	raw, err := fsx.ReadProtectedFile(path, fsx.ReadPolicy{
		MaxBytes:        maxKey32FileBytes,
		Permissions:     fsx.OwnerOnly,
		Owner:           fsx.OwnerCurrentUser,
		RequireNonEmpty: true,
	})
	if err != nil {
		return [32]byte{}, err
	}
	defer clear(raw)
	return DecodeKey32(raw)
}
