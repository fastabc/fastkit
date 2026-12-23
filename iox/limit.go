// Package iox provides small, transport-independent I/O helpers.
package iox

import (
	"errors"
	"io"
)

// ErrLimitExceeded reports input larger than the allowed byte count.
var ErrLimitExceeded = errors.New("iox: input exceeds byte limit")

// ErrInvalidLimit reports a negative limit.
var ErrInvalidLimit = errors.New("iox: byte limit must not be negative")

// ReadAllMax reads a complete input of at most max bytes. Exactly max bytes
// are allowed. It may consume one additional byte to detect overflow. On error
// it returns no partial input; it does not close, cancel, or set deadlines on r.
func ReadAllMax(r io.Reader, max int64) ([]byte, error) {
	if max < 0 {
		return nil, ErrInvalidLimit
	}
	limited := &io.LimitedReader{R: r, N: max}
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if limited.N != 0 {
		return data, nil
	}
	var extra [1]byte
	if _, err := io.ReadFull(r, extra[:]); err != nil {
		if err == io.EOF {
			return data, nil
		}
		return nil, err
	}
	return nil, ErrLimitExceeded
}
