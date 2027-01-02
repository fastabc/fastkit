package cryptox

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"os"
	"strings"
	"sync"

	"github.com/fastabc/fastkit/fsx"
)

const (
	activeKeyFileName = "active"
	maxKeyIDLen       = 128
	maxKeyRingUnwrap  = 32
)

var (
	// ErrInvalidKeyID reports an unsafe or malformed key identifier.
	ErrInvalidKeyID = errors.New("cryptox: invalid key identifier")
	// ErrInvalidKeyMaterial reports a missing, all-zero, or wrong-length 32-byte key.
	ErrInvalidKeyMaterial = errors.New("cryptox: invalid key material")
	// ErrKeyNotFound reports an unknown key identifier in a KeyRing.
	ErrKeyNotFound = errors.New("cryptox: key not found")
	// ErrKeyRingClosed reports use of a closed KeyRing.
	ErrKeyRingClosed = errors.New("cryptox: key ring closed")
)

// KeyRing supplies versioned 32-byte key-encryption keys (KEKs) with
// zero-downtime key rotation. Identifiers must never be reused for different
// key material.
type KeyRing interface {
	Active(ctx context.Context) (keyID string, key [32]byte, err error)
	Lookup(ctx context.Context, keyID string) (key [32]byte, err error)
}

// ValidKeyID reports whether id is a safe key identifier (1..128 ASCII
// [0-9A-Za-z._-], not starting with '.').
func ValidKeyID(id string) bool {
	if len(id) < 1 || len(id) > maxKeyIDLen || id[0] == '.' {
		return false
	}
	for i := range len(id) {
		if !isKeyIDChar(id[i]) {
			return false
		}
	}
	return true
}

func isKeyIDChar(ch byte) bool {
	return (ch >= '0' && ch <= '9') ||
		(ch >= 'A' && ch <= 'Z') ||
		(ch >= 'a' && ch <= 'z') ||
		ch == '.' || ch == '-' || ch == '_'
}

// StaticKeyRing holds an immutable in-memory copy of versioned 32-byte keys.
// Call Close when finished to zeroize stored key bytes.
type StaticKeyRing struct {
	mu     sync.RWMutex
	closed bool
	active string
	keys   map[string][32]byte
}

var _ KeyRing = (*StaticKeyRing)(nil)

// NewStaticKeyRing copies all provided 32-byte keys into a new StaticKeyRing.
func NewStaticKeyRing(activeKeyID string, keys map[string][32]byte) (*StaticKeyRing, error) {
	if !ValidKeyID(activeKeyID) || len(keys) == 0 {
		return nil, ErrInvalidKeyConfig
	}
	copied := make(map[string][32]byte, len(keys))
	for id, k := range keys {
		if !ValidKeyID(id) {
			zeroKeyMap(copied)
			return nil, ErrInvalidKeyID
		}
		if k == ([32]byte{}) {
			zeroKeyMap(copied)
			return nil, ErrInvalidKeyMaterial
		}
		copied[id] = k
	}
	if _, ok := copied[activeKeyID]; !ok {
		zeroKeyMap(copied)
		return nil, ErrInvalidKeyConfig
	}
	return &StaticKeyRing{active: activeKeyID, keys: copied}, nil
}

// Active returns the active key identifier and a copy of its 32-byte key.
func (r *StaticKeyRing) Active(ctx context.Context) (string, [32]byte, error) {
	if err := ctx.Err(); err != nil {
		return "", [32]byte{}, err
	}
	if r == nil {
		return "", [32]byte{}, ErrKeyRingClosed
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return "", [32]byte{}, ErrKeyRingClosed
	}
	k, ok := r.keys[r.active]
	if !ok {
		return "", [32]byte{}, ErrKeyNotFound
	}
	return r.active, k, nil
}

// Lookup returns a copy of the 32-byte key identified by keyID.
func (r *StaticKeyRing) Lookup(ctx context.Context, keyID string) ([32]byte, error) {
	if err := ctx.Err(); err != nil {
		return [32]byte{}, err
	}
	if !ValidKeyID(keyID) {
		return [32]byte{}, ErrInvalidKeyID
	}
	if r == nil {
		return [32]byte{}, ErrKeyRingClosed
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return [32]byte{}, ErrKeyRingClosed
	}
	k, ok := r.keys[keyID]
	if !ok {
		return [32]byte{}, ErrKeyNotFound
	}
	return k, nil
}

// Close zeroizes copied keys and rejects subsequent lookups. Idempotent.
func (r *StaticKeyRing) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	zeroKeyMap(r.keys)
	r.keys = nil
	r.active = ""
	return nil
}

func zeroKeyMap(m map[string][32]byte) {
	for id := range m {
		m[id] = [32]byte{}
		delete(m, id)
	}
}

// FileKeyRing reads a host-managed KEK ring outside the encrypted data store.
// "active" holds the active key ID (plus optional trailing newline); each
// "<id>.key" holds exactly 32 raw random bytes with owner-only permissions
// (0400 or 0600 on Unix). Rotate by writing a new "<id>.key" and atomically
// renaming "active".
type FileKeyRing struct {
	mu     sync.RWMutex
	closed bool
	dir    string
	root   *os.Root
}

var _ KeyRing = (*FileKeyRing)(nil)

// KeyRingUnwrapper is implemented by KeyRing wrappers (such as domain or
// caching rings) that delegate to an underlying KeyRing.
type KeyRingUnwrapper interface {
	Unwrap() KeyRing
}

// FileKeyRingOf walks kr and any KeyRingUnwrapper chain to locate an underlying
// *FileKeyRing (for example to verify key directories do not overlap state dirs).
func FileKeyRingOf(kr KeyRing) (*FileKeyRing, bool) {
	for range maxKeyRingUnwrap {
		if kr == nil {
			return nil, false
		}
		if fkr, ok := kr.(*FileKeyRing); ok {
			return fkr, fkr != nil
		}
		u, ok := kr.(KeyRingUnwrapper)
		if !ok {
			return nil, false
		}
		// Interface values can wrap slices, maps, or structs with
		// non-comparable fields. The depth budget already bounds cycles.
		kr = u.Unwrap()
	}
	return nil, false
}

// OpenFileKeyRing pins an existing private (0700 on Unix, owned by the current
// user), non-symlink key directory via fsx.OpenPrivateRoot.
func OpenFileKeyRing(dir string) (*FileKeyRing, error) {
	root, resolved, err := fsx.OpenPrivateRoot(dir, fsx.PrivateRootOptions{
		Create: false,
		Owner:  fsx.OwnerCurrentUser,
	})
	if err != nil {
		return nil, err
	}
	return &FileKeyRing{dir: resolved, root: root}, nil
}

// Dir returns the resolved directory path pinned by this FileKeyRing.
// Hosts use this to verify key rings do not overlap state directories.
func (k *FileKeyRing) Dir() string {
	if k == nil {
		return ""
	}
	return k.dir
}

// Close releases the pinned directory root. Idempotent.
func (k *FileKeyRing) Close() error {
	if k == nil {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return nil
	}
	k.closed = true
	if k.root == nil {
		return nil
	}
	err := k.root.Close()
	k.root = nil
	return err
}

// Active reads "active" and returns the active key ID and 32-byte key.
func (k *FileKeyRing) Active(ctx context.Context) (string, [32]byte, error) {
	if err := ctx.Err(); err != nil {
		return "", [32]byte{}, err
	}
	raw, err := k.readFile(ctx, activeKeyFileName, maxKeyIDLen+2)
	if err != nil {
		return "", [32]byte{}, err
	}
	id := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	clear(raw)
	if !ValidKeyID(id) {
		return "", [32]byte{}, ErrInvalidKeyID
	}
	key, err := k.Lookup(ctx, id)
	if err != nil {
		return "", [32]byte{}, err
	}
	return id, key, nil
}

// Lookup reads "<keyID>.key" and returns its 32-byte key material.
func (k *FileKeyRing) Lookup(ctx context.Context, keyID string) ([32]byte, error) {
	var key [32]byte
	if err := ctx.Err(); err != nil {
		return key, err
	}
	if !ValidKeyID(keyID) {
		return key, ErrInvalidKeyID
	}
	data, err := k.readFile(ctx, keyID+".key", int64(len(key)))
	defer clear(data)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return key, ErrKeyNotFound
		}
		return key, err
	}
	if len(data) != len(key) {
		return key, ErrInvalidKeyMaterial
	}
	copy(key[:], data)
	if key == ([32]byte{}) {
		return [32]byte{}, ErrInvalidKeyMaterial
	}
	return key, nil
}

func (k *FileKeyRing) readFile(ctx context.Context, name string, maxBytes int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if k == nil {
		return nil, ErrKeyRingClosed
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	if k.closed || k.root == nil {
		return nil, ErrKeyRingClosed
	}
	data, err := fsx.ReadRegularAt(k.root, name, fsx.ReadPolicy{
		MaxBytes:        maxBytes,
		Permissions:     fsx.OwnerOnly,
		Owner:           fsx.OwnerCurrentUser,
		RequireNonEmpty: true,
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		clear(data)
		return nil, err
	}
	return data, nil
}

// DeriveSubKey derives a domain-separated 32-byte subkey from master using
// HKDF-SHA256 (RFC 5869). Both salt (e.g. cluster scope) and domainInfo
// (e.g. "app.config.v1") must be non-empty.
func DeriveSubKey(master [32]byte, salt, domainInfo string) ([32]byte, error) {
	defer clear(master[:])
	if master == ([32]byte{}) {
		return [32]byte{}, ErrInvalidKeyMaterial
	}
	if salt == "" || domainInfo == "" {
		return [32]byte{}, ErrInvalidKeyConfig
	}
	raw, err := hkdf.Key(sha256.New, master[:], []byte(salt), domainInfo, 32)
	if err != nil {
		return [32]byte{}, err
	}
	defer clear(raw)
	var out [32]byte
	copy(out[:], raw)
	if out == ([32]byte{}) {
		return [32]byte{}, ErrInvalidKeyMaterial
	}
	return out, nil
}

type domainKeyRing struct {
	master       KeyRing
	clusterScope string
	domain       string
}

// NewDomainKeyRing wraps master to derive isolated 32-byte subkeys per
// (clusterScope, domain) via HKDF-SHA256 while preserving keyID rotation.
func NewDomainKeyRing(master KeyRing, clusterScope, domain string) (KeyRing, error) {
	if master == nil || clusterScope == "" || domain == "" {
		return nil, ErrInvalidKeyConfig
	}
	return &domainKeyRing{
		master:       master,
		clusterScope: clusterScope,
		domain:       domain,
	}, nil
}

// Unwrap returns the underlying master KeyRing (e.g. for FileKeyRing.Dir checks).
func (d *domainKeyRing) Unwrap() KeyRing { return d.master }

func (d *domainKeyRing) Active(ctx context.Context) (string, [32]byte, error) {
	id, raw, err := d.master.Active(ctx)
	defer clear(raw[:])
	if err != nil {
		return "", [32]byte{}, err
	}
	sub, err := DeriveSubKey(raw, d.clusterScope, d.domain)
	if err != nil {
		return "", [32]byte{}, err
	}
	return id, sub, nil
}

func (d *domainKeyRing) Lookup(ctx context.Context, keyID string) ([32]byte, error) {
	raw, err := d.master.Lookup(ctx, keyID)
	defer clear(raw[:])
	if err != nil {
		return [32]byte{}, err
	}
	return DeriveSubKey(raw, d.clusterScope, d.domain)
}
