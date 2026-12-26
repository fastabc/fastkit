package tlsstore

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/fastabc/fastkit/cryptox"
	"github.com/fastabc/fastkit/fsx"
)

// TicketKeySize is the fixed TLS session ticket key length expected by
// crypto/tls.Config.SetSessionTicketKeys.
const TicketKeySize = 32

const maxTicketKeyFileBytes = 64 << 10

// TicketKey is a fixed-size 32-byte TLS session ticket encryption key.
type TicketKey [TicketKeySize]byte

// TicketKeySource loads and atomically reloads TLS session ticket keys so
// clients can resume sessions across rotations without rebuilding *tls.Config.
type TicketKeySource interface {
	Load() []TicketKey
	Reload(ctx context.Context) error
	Path() string
}

type loaderTicketKeySource struct {
	path   string
	loader func(context.Context) ([]byte, error)
	gate   chan struct{} // serializes reloads without swallowing a waiter's cancellation
	cur    atomic.Value  // []TicketKey
}

// NewFileTicketKeySource constructs a TicketKeySource backed by a local file
// enforced with bounded size, non-symlink regular file, 0600/0640 permissions,
// and current-user or root ownership.
func NewFileTicketKeySource(path string) (TicketKeySource, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, errors.New("tlsstore/ticketkeys: empty file path")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return nil, fmt.Errorf("tlsstore/ticketkeys: resolve path: %w", err)
	}
	return newTicketKeySource(context.Background(), abs, func(ctx context.Context) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		raw, err := fsx.ReadProtectedFile(abs, fsx.ReadPolicy{
			MaxBytes:        maxTicketKeyFileBytes,
			Permissions:     fsx.GroupReadable,
			Owner:           fsx.OwnerCurrentUserOrRoot,
			RequireNonEmpty: true,
		})
		if err != nil {
			return nil, fmt.Errorf("tlsstore/ticketkeys: read protected file: %w", err)
		}
		return raw, nil
	})
}

// NewBytesTicketKeySource constructs a TicketKeySource backed by a byte loader.
// Reload zeroizes the slice returned by loader after parsing; callers reusing
// a backing buffer should return a clone.
func NewBytesTicketKeySource(loader func() ([]byte, error)) (TicketKeySource, error) {
	if loader == nil {
		return nil, errors.New("tlsstore/ticketkeys: nil loader")
	}
	return NewContextTicketKeySource(context.Background(), func(ctx context.Context) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return loader()
	})
}

// NewContextTicketKeySource constructs a TicketKeySource backed by a
// context-aware loader (for example a secret resolver or remote KMS).
// Concurrent reloads are serialized; waiting respects ctx, and cancellation
// observed before publication leaves the prior keys intact. The loader should
// honor ctx during its own I/O and return a buffer owned by this source;
// Reload clears that buffer, including on error.
func NewContextTicketKeySource(ctx context.Context, loader func(context.Context) ([]byte, error)) (TicketKeySource, error) {
	return newTicketKeySource(ctx, "", loader)
}

func newTicketKeySource(ctx context.Context, path string, loader func(context.Context) ([]byte, error)) (TicketKeySource, error) {
	if loader == nil {
		return nil, errors.New("tlsstore/ticketkeys: nil loader")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s := &loaderTicketKeySource{path: path, loader: loader, gate: make(chan struct{}, 1)}
	if err := s.Reload(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *loaderTicketKeySource) Path() string { return s.path }

func (s *loaderTicketKeySource) Load() []TicketKey {
	v, _ := s.cur.Load().([]TicketKey)
	return slices.Clone(v)
}

func (s *loaderTicketKeySource) Reload(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case s.gate <- struct{}{}:
		defer func() { <-s.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := s.loader(ctx)
	defer clear(raw)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	keys, err := ParseTicketKeys(raw)
	if err != nil {
		return fmt.Errorf("tlsstore/ticketkeys: parse %s: %w", s.sourceName(), err)
	}
	if err := ctx.Err(); err != nil {
		clear(keys)
		return err
	}
	s.cur.Store(keys)
	return nil
}

func (s *loaderTicketKeySource) sourceName() string {
	if s.path != "" {
		return s.path
	}
	return "ticket key material"
}

// ParseTicketKeys parses raw 32-byte key material or multi-line hex / base64
// session ticket keys (ignoring blank lines and '#' comments). All-zero keys
// are rejected via fastkit/cryptox.
func ParseTicketKeys(raw []byte) ([]TicketKey, error) {
	if len(raw) == TicketKeySize {
		k, err := cryptox.DecodeKey32(raw)
		if err != nil {
			return nil, fmt.Errorf("tlsstore: invalid raw session ticket key: %w", err)
		}
		return []TicketKey{TicketKey(k)}, nil
	}
	var out []TicketKey
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, err := cryptox.ParseKey32String(line)
		if err != nil {
			return nil, fmt.Errorf("tlsstore: invalid session ticket key: %w", err)
		}
		out = append(out, TicketKey(k))
	}
	if len(out) == 0 {
		return nil, errors.New("tlsstore: no valid session ticket keys")
	}
	return out, nil
}

// TicketKeysAsBytes converts []TicketKey into the [][32]byte slice accepted by
// crypto/tls.Config.SetSessionTicketKeys.
func TicketKeysAsBytes(keys []TicketKey) [][32]byte {
	if len(keys) == 0 {
		return nil
	}
	out := make([][32]byte, len(keys))
	for i := range keys {
		out[i] = [32]byte(keys[i])
	}
	return out
}
