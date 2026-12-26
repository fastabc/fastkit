package encrypted

import (
	"context"
	"encoding/binary"
	"errors"
	"maps"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fastabc/fastkit/cryptox"
	"github.com/fastabc/fastkit/objstore"
)

const (
	aadDomain          = "fastkit.objstore.enc.v1"
	maxScopeLen        = 256
	defaultMaxPlain    = 16 << 20
	hardMaxPlain       = 64 << 20
	maxRekeyCASRetries = 8
)

var (
	// ErrInvalidPolicy reports missing Scope, Keys, or empty/conflicting Kinds/ProtectAll.
	ErrInvalidPolicy = errors.New("objstore/encrypted: invalid encryption policy")
	// ErrInvalidCiphertext reports a malformed, unauthenticated, or unexpected
	// plaintext record for a protected Kind.
	ErrInvalidCiphertext = errors.New("objstore/encrypted: invalid or unauthenticated ciphertext")
	// ErrPayloadTooLarge reports a plaintext payload exceeding Policy.MaxPlaintext.
	ErrPayloadTooLarge = errors.New("objstore/encrypted: plaintext exceeds size limit")
)

// Policy configures transparent encryption at rest for an objstore.Store.
type Policy struct {
	// Scope uniquely identifies this cluster or deployment and is bound into
	// AEAD AAD to prevent cross-deployment ciphertext replay. Must be 1..256
	// bytes of valid UTF-8 with no control characters or leading/trailing
	// whitespace (identifiers like "example.local:ctrl-1" or SPIFFE URIs are valid).
	Scope string
	// Kinds is the explicit allowlist of Object.Key.Kind values encrypted at
	// rest. Either Kinds must contain at least one enabled kind, or ProtectAll
	// must be true (not both; zero-value Policy fails closed).
	Kinds map[string]bool
	// ProtectAll encrypts every object at rest (fail-closed, never bypassing
	// empty or unknown kinds). Mutually exclusive with a non-empty Kinds allowlist.
	ProtectAll bool
	// Keys supplies active and historical 32-byte KEKs (e.g. FileKeyRing or
	// DomainKeyRing).
	Keys cryptox.KeyRing
	// MaxPlaintext bounds plaintext Object.Data length (default 16 MiB, cap 64 MiB).
	MaxPlaintext int
	// AllowPlaintextRead permits reading unencrypted records during an online
	// migration window (default false: fail-closed). Records carrying the FKE2
	// envelope magic are always authenticated strictly even when true.
	AllowPlaintextRead bool
}

// Store wraps an objstore.Store with transparent AES-256-GCM encryption for
// configured Kinds while preserving CAS, transactions, fencing, WatchFrom,
// and zero-decryption ListMeta. Use objstore.LeaseStoreOf to access an
// underlying LeaseStore through encrypted wrappers.
type Store struct {
	inner      objstore.Store
	scope      string
	kinds      map[string]bool
	protectAll bool
	keys       cryptox.KeyRing
	maxPlain   int
	allowPlain bool
	aeads      *aeadCache
}

var (
	_ objstore.Store              = (*Store)(nil)
	_ objstore.MetaLister         = (*Store)(nil)
	_ objstore.TransactionLimiter = (*Store)(nil)
	_ objstore.Unwrapper          = (*Store)(nil)
	_ objstore.ResumeWatcher      = (*Store)(nil)
)

func validScope(scope string) bool {
	if len(scope) < 1 || len(scope) > maxScopeLen || strings.TrimSpace(scope) != scope || !utf8.ValidString(scope) {
		return false
	}
	for i := range len(scope) {
		ch := scope[i]
		if ch < 0x20 || ch == 0x7f {
			return false
		}
	}
	return true
}

// Wrap constructs an encrypted Store view over inner.
func Wrap(inner objstore.Store, policy Policy) (*Store, error) {
	if inner == nil || policy.Keys == nil || !validScope(policy.Scope) {
		return nil, ErrInvalidPolicy
	}
	kinds := make(map[string]bool, len(policy.Kinds))
	for k, enabled := range policy.Kinds {
		if enabled && k != "" {
			kinds[k] = true
		}
	}
	if policy.ProtectAll == (len(kinds) > 0) {
		return nil, ErrInvalidPolicy
	}
	maxPlain := policy.MaxPlaintext
	if maxPlain <= 0 {
		maxPlain = defaultMaxPlain
	}
	if maxPlain > hardMaxPlain {
		maxPlain = hardMaxPlain
	}
	return &Store{
		inner:      inner,
		scope:      policy.Scope,
		kinds:      kinds,
		protectAll: policy.ProtectAll,
		keys:       policy.Keys,
		maxPlain:   maxPlain,
		allowPlain: policy.AllowPlaintextRead,
		aeads:      newAEADCache(),
	}, nil
}

// Unwrap returns the underlying unencrypted store (for tests, LeaseStoreOf, or raw inspection).
func (s *Store) Unwrap() objstore.Store { return s.inner }

// Close clears cached AEAD cipher instances held by this wrapper. It does not
// close the wrapped inner Store (callers retain ownership of inner). Idempotent.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.aeads.clear()
	return nil
}

// MaxTransactionChanges implements objstore.TransactionLimiter.
func (s *Store) MaxTransactionChanges() int {
	return objstore.MaxTransactionChanges(s.inner)
}

func (s *Store) protects(kind string) bool {
	if s.protectAll {
		return true
	}
	return s.kinds[kind]
}

func (s *Store) aad(key objstore.Key, keyID string) []byte {
	key = key.Normalized()
	parts := [...]string{aadDomain, s.scope, key.Scope, key.Kind, key.Name, keyID}
	total := 0
	for _, p := range parts {
		total += 4 + len(p)
	}
	buf := make([]byte, 0, total)
	for _, p := range parts {
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(p)))
		buf = append(buf, p...)
	}
	return buf
}

func (s *Store) sealObject(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	if err := obj.Key.Validate(); err != nil {
		return objstore.Object{}, err
	}
	if !s.protects(obj.Key.Kind) {
		return obj, nil
	}
	if len(obj.Data) > s.maxPlain {
		return objstore.Object{}, ErrPayloadTooLarge
	}
	keyID, key, err := s.keys.Active(ctx)
	defer clear(key[:])
	if err != nil {
		return objstore.Object{}, err
	}
	if !cryptox.ValidKeyID(keyID) {
		return objstore.Object{}, cryptox.ErrInvalidKeyID
	}
	aead, err := s.aeads.getOrBuild(keyID, key)
	if err != nil {
		return objstore.Object{}, err
	}
	ct := aead.Seal(nil, nil, obj.Data, s.aad(obj.Key, keyID))
	raw, err := encodeBinaryEnvelope(keyID, ct)
	if err != nil {
		return objstore.Object{}, err
	}
	out := obj
	out.Data = raw
	return out, nil
}

func (s *Store) openObject(ctx context.Context, obj objstore.Object) (objstore.Object, string, error) {
	if err := obj.Key.Validate(); err != nil {
		return objstore.Object{}, "", err
	}
	if !s.protects(obj.Key.Kind) {
		return obj, "", nil
	}
	keyID, ct, isEnv, err := decodeEnvelope(obj.Data)
	if !isEnv {
		if s.allowPlain {
			return obj, "", nil
		}
		return objstore.Object{}, "", ErrInvalidCiphertext
	}
	if err != nil {
		return objstore.Object{}, "", err
	}
	key, err := s.keys.Lookup(ctx, keyID)
	defer clear(key[:])
	if err != nil {
		return objstore.Object{}, "", err
	}
	aead, err := s.aeads.getOrBuild(keyID, key)
	if err != nil {
		return objstore.Object{}, "", err
	}
	plain, err := aead.Open(nil, nil, ct, s.aad(obj.Key, keyID))
	if err != nil {
		return objstore.Object{}, "", ErrInvalidCiphertext
	}
	out := obj
	out.Data = plain
	return out, keyID, nil
}

// Get implements objstore.Store.
func (s *Store) Get(ctx context.Context, key objstore.Key) (objstore.Object, error) {
	obj, err := s.inner.Get(ctx, key)
	if err != nil {
		return objstore.Object{}, err
	}
	out, _, err := s.openObject(ctx, obj)
	return out, err
}

// List implements objstore.Store.
func (s *Store) List(ctx context.Context, r objstore.Range) ([]objstore.Object, error) {
	objs, err := s.inner.List(ctx, r)
	if err != nil {
		return nil, err
	}
	if r.KeysOnly {
		for i, obj := range objs {
			objs[i] = objstore.Object{Key: obj.Key, Revision: obj.Revision}
		}
		return objs, nil
	}
	for i := range objs {
		opened, _, err := s.openObject(ctx, objs[i])
		if err != nil {
			return nil, err
		}
		objs[i] = opened
	}
	return objs, nil
}

// ListMeta implements objstore.MetaLister without decrypting Object.Data.
func (s *Store) ListMeta(ctx context.Context, r objstore.Range) ([]objstore.ObjectMeta, error) {
	return objstore.ListMeta(ctx, s.inner, r)
}

// View implements objstore.Store.
func (s *Store) View(ctx context.Context, ranges []objstore.Range) (objstore.View, error) {
	v, err := s.inner.View(ctx, ranges)
	if err != nil {
		return objstore.View{}, err
	}
	for r, objs := range v.Objects {
		if r.KeysOnly {
			for i, obj := range objs {
				objs[i] = objstore.Object{Key: obj.Key, Revision: obj.Revision}
			}
			continue
		}
		for i := range objs {
			opened, _, err := s.openObject(ctx, objs[i])
			if err != nil {
				return objstore.View{}, err
			}
			objs[i] = opened
		}
		v.Objects[r] = objs
	}
	return v, nil
}

// Put implements objstore.Store.
func (s *Store) Put(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	plain := append([]byte(nil), obj.Data...)
	sealed, err := s.sealObject(ctx, obj)
	if err != nil {
		return objstore.Object{}, err
	}
	saved, err := s.inner.Put(ctx, sealed)
	if err != nil {
		return objstore.Object{}, err
	}
	if s.protects(saved.Key.Kind) {
		saved.Data = plain
	}
	return saved, nil
}

// Create implements objstore.Store.
func (s *Store) Create(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	plain := append([]byte(nil), obj.Data...)
	sealed, err := s.sealObject(ctx, obj)
	if err != nil {
		return objstore.Object{}, err
	}
	saved, err := s.inner.Create(ctx, sealed)
	if err != nil {
		return objstore.Object{}, err
	}
	if s.protects(saved.Key.Kind) {
		saved.Data = plain
	}
	return saved, nil
}

// Delete implements objstore.Store.
func (s *Store) Delete(ctx context.Context, key objstore.Key) error {
	return s.inner.Delete(ctx, key)
}

// DeleteIfRevision implements objstore.Store.
func (s *Store) DeleteIfRevision(ctx context.Context, key objstore.Key, rev int64) error {
	return s.inner.DeleteIfRevision(ctx, key, rev)
}

// DeleteBatch implements objstore.Store.
func (s *Store) DeleteBatch(ctx context.Context, keys []objstore.Key) (int, error) {
	return s.inner.DeleteBatch(ctx, keys)
}

// Apply implements objstore.Store.
func (s *Store) Apply(ctx context.Context, changes []objstore.Change) (int64, error) {
	if err := objstore.ValidateChanges(changes); err != nil {
		return 0, err
	}
	encoded := make([]objstore.Change, len(changes))
	for i, ch := range changes {
		if ch.Delete || ch.CheckOnly || !s.protects(ch.Object.Key.Kind) {
			encoded[i] = ch
			continue
		}
		sealed, err := s.sealObject(ctx, ch.Object)
		if err != nil {
			return 0, err
		}
		ch.Object = sealed
		encoded[i] = ch
	}
	return s.inner.Apply(ctx, encoded)
}

// Watch implements objstore.Store, decrypting protected EventPut payloads.
// If decryption fails on a received event, the upstream watch context is
// canceled and the returned channel is closed immediately (fail-closed).
func (s *Store) Watch(ctx context.Context, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	watchCtx, cancel := context.WithCancel(ctx)
	rawCh, err := s.inner.Watch(watchCtx, ranges...)
	if err != nil {
		cancel()
		return nil, err
	}
	return s.wrapWatchStream(watchCtx, cancel, rawCh), nil
}

// WatchFrom implements objstore.ResumeWatcher when the underlying store
// supports resumption, decrypting protected EventPut payloads fail-closed.
func (s *Store) WatchFrom(ctx context.Context, afterRevision int64, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	watchCtx, cancel := context.WithCancel(ctx)
	rawCh, err := objstore.WatchFrom(watchCtx, s.inner, afterRevision, ranges...)
	if err != nil {
		cancel()
		return nil, err
	}
	return s.wrapWatchStream(watchCtx, cancel, rawCh), nil
}

func (s *Store) wrapWatchStream(ctx context.Context, cancel context.CancelFunc, rawCh <-chan objstore.RevisionBatch) <-chan objstore.RevisionBatch {
	out := make(chan objstore.RevisionBatch, max(cap(rawCh), 16))
	go func() {
		defer cancel()
		defer close(out)
		for {
			select {
			case <-ctx.Done():
				return
			case batch, ok := <-rawCh:
				if !ok {
					return
				}
				decoded := objstore.RevisionBatch{
					Revision: batch.Revision,
					Events:   make([]objstore.Event, len(batch.Events)),
				}
				for i, ev := range batch.Events {
					if ev.Type == objstore.EventPut && s.protects(ev.Object.Key.Kind) {
						opened, _, openErr := s.openObject(ctx, ev.Object)
						if openErr != nil {
							return
						}
						ev.Object = opened
					}
					decoded.Events[i] = ev
				}
				select {
				case out <- decoded:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return out
}

// GrantLease implements objstore.Store.
func (s *Store) GrantLease(ctx context.Context, ttl time.Duration) (objstore.LeaseID, error) {
	return s.inner.GrantLease(ctx, ttl)
}

// KeepAlive implements objstore.Store.
func (s *Store) KeepAlive(ctx context.Context, id objstore.LeaseID) error {
	return s.inner.KeepAlive(ctx, id)
}

// RevokeLease implements objstore.Store.
func (s *Store) RevokeLease(ctx context.Context, id objstore.LeaseID) error {
	return s.inner.RevokeLease(ctx, id)
}

// PutWithLease implements objstore.Store.
func (s *Store) PutWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	plain := append([]byte(nil), obj.Data...)
	sealed, err := s.sealObject(ctx, obj)
	if err != nil {
		return objstore.Object{}, err
	}
	saved, err := s.inner.PutWithLease(ctx, sealed, lease)
	if err != nil {
		return objstore.Object{}, err
	}
	if s.protects(saved.Key.Kind) {
		saved.Data = plain
	}
	return saved, nil
}

// CreateWithLease implements objstore.Store.
func (s *Store) CreateWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	plain := append([]byte(nil), obj.Data...)
	sealed, err := s.sealObject(ctx, obj)
	if err != nil {
		return objstore.Object{}, err
	}
	saved, err := s.inner.CreateWithLease(ctx, sealed, lease)
	if err != nil {
		return objstore.Object{}, err
	}
	if s.protects(saved.Key.Kind) {
		saved.Data = plain
	}
	return saved, nil
}

// Fenced implements objstore.Store, preserving backend-native fencing.
func (s *Store) Fenced(source objstore.FenceTokenSource) objstore.Store {
	return &Store{
		inner:      s.inner.Fenced(source),
		scope:      s.scope,
		kinds:      maps.Clone(s.kinds),
		protectAll: s.protectAll,
		keys:       s.keys,
		maxPlain:   s.maxPlain,
		allowPlain: s.allowPlain,
		aeads:      s.aeads,
	}
}
