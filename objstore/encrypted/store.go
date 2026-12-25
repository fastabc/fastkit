package encrypted

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"github.com/fastabc/fastkit/cryptox"
	"github.com/fastabc/fastkit/objstore"
)

const (
	envelopeMarker     = "fastkit.objstore.v1"
	envelopeVersion    = 1
	aadDomain          = "fastkit.objstore.enc.v1"
	defaultMaxPlain    = 16 << 20
	hardMaxPlain       = 64 << 20
	maxRekeyCASRetries = 8
)

var (
	// ErrInvalidPolicy reports missing Scope, Keys, or empty Kinds allowlist.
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
	// AEAD AAD to prevent cross-deployment ciphertext replay.
	Scope string
	// Kinds is the explicit allowlist of Object.Key.Kind values encrypted at
	// rest. Must contain at least one enabled kind (fail-closed).
	Kinds map[string]bool
	// Keys supplies active and historical 32-byte KEKs (e.g. FileKeyRing or
	// DomainKeyRing).
	Keys cryptox.KeyRing
	// MaxPlaintext bounds plaintext Object.Data length (default 16 MiB, cap 64 MiB).
	MaxPlaintext int
	// AllowPlaintextRead permits reading legacy unencrypted records during an
	// online migration window (default false: fail-closed). Records carrying the
	// encrypted envelope marker are always authenticated strictly even when true.
	AllowPlaintextRead bool
}

type envelope struct {
	Marker     string `json:"enc"`
	Version    int    `json:"v"`
	KeyID      string `json:"kid"`
	Ciphertext string `json:"ct"`
}

// Store wraps an objstore.Store with transparent AES-256-GCM encryption for
// configured Kinds while preserving CAS, transactions, fencing, and zero-
// decryption ListMeta.
type Store struct {
	inner      objstore.Store
	scope      string
	kinds      map[string]bool
	keys       cryptox.KeyRing
	maxPlain   int
	allowPlain bool
}

var (
	_ objstore.Store              = (*Store)(nil)
	_ objstore.MetaLister         = (*Store)(nil)
	_ objstore.TransactionLimiter = (*Store)(nil)
)

// Wrap constructs an encrypted Store view over inner.
func Wrap(inner objstore.Store, policy Policy) (*Store, error) {
	if inner == nil || policy.Keys == nil || !cryptox.ValidKeyID(policy.Scope) {
		return nil, ErrInvalidPolicy
	}
	kinds := make(map[string]bool, len(policy.Kinds))
	for k, enabled := range policy.Kinds {
		if enabled && k != "" {
			kinds[k] = true
		}
	}
	if len(kinds) == 0 {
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
		keys:       policy.Keys,
		maxPlain:   maxPlain,
		allowPlain: policy.AllowPlaintextRead,
	}, nil
}

// Unwrap returns the underlying unencrypted store (for tests or raw inspection).
func (s *Store) Unwrap() objstore.Store { return s.inner }

// MaxTransactionChanges implements objstore.TransactionLimiter.
func (s *Store) MaxTransactionChanges() int {
	return objstore.MaxTransactionChanges(s.inner)
}

func (s *Store) protects(kind string) bool {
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

func newAEAD(k [32]byte) (cipher.AEAD, error) {
	defer clear(k[:])
	if k == ([32]byte{}) {
		return nil, cryptox.ErrInvalidKeyMaterial
	}
	block, err := aes.NewCipher(k[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (s *Store) sealObject(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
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
	aead, err := newAEAD(key)
	if err != nil {
		return objstore.Object{}, err
	}
	ct := aead.Seal(nil, nil, obj.Data, s.aad(obj.Key, keyID))
	raw, err := json.Marshal(envelope{
		Marker:     envelopeMarker,
		Version:    envelopeVersion,
		KeyID:      keyID,
		Ciphertext: base64.RawURLEncoding.EncodeToString(ct),
	})
	if err != nil {
		return objstore.Object{}, err
	}
	out := obj
	out.Data = raw
	return out, nil
}

func (s *Store) openObject(ctx context.Context, obj objstore.Object) (objstore.Object, string, error) {
	if !s.protects(obj.Key.Kind) {
		return obj, "", nil
	}
	var env envelope
	parsed := json.Unmarshal(obj.Data, &env) == nil && env.Marker == envelopeMarker
	if !parsed {
		if s.allowPlain {
			return obj, "", nil
		}
		return objstore.Object{}, "", ErrInvalidCiphertext
	}
	if env.Version != envelopeVersion || !cryptox.ValidKeyID(env.KeyID) || env.Ciphertext == "" {
		return objstore.Object{}, "", ErrInvalidCiphertext
	}
	ct, err := base64.RawURLEncoding.Strict().DecodeString(env.Ciphertext)
	if err != nil {
		return objstore.Object{}, "", ErrInvalidCiphertext
	}
	key, err := s.keys.Lookup(ctx, env.KeyID)
	defer clear(key[:])
	if err != nil {
		return objstore.Object{}, "", err
	}
	aead, err := newAEAD(key)
	if err != nil {
		return objstore.Object{}, "", err
	}
	plain, err := aead.Open(nil, nil, ct, s.aad(obj.Key, env.KeyID))
	if err != nil {
		return objstore.Object{}, "", ErrInvalidCiphertext
	}
	out := obj
	out.Data = plain
	return out, env.KeyID, nil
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
// If decryption fails on a received event, the returned watch channel is closed
// immediately (fail-closed).
func (s *Store) Watch(ctx context.Context, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	rawCh, err := s.inner.Watch(ctx, ranges...)
	if err != nil {
		return nil, err
	}
	out := make(chan objstore.RevisionBatch, max(cap(rawCh), 16))
	go func() {
		defer close(out)
		for batch := range rawCh {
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
	}()
	return out, nil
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
		keys:       s.keys,
		maxPlain:   s.maxPlain,
		allowPlain: s.allowPlain,
	}
}

// Rekey re-encrypts protected objects matching r whose ciphertext is not
// sealed under the current active keyID, using per-object CAS writes.
func (s *Store) Rekey(ctx context.Context, r objstore.Range) (int, error) {
	activeID, activeKey, err := s.keys.Active(ctx)
	clear(activeKey[:])
	if err != nil {
		return 0, err
	}
	if !cryptox.ValidKeyID(activeID) {
		return 0, cryptox.ErrInvalidKeyID
	}
	metas, err := objstore.ListMeta(ctx, s.inner, r)
	if err != nil {
		return 0, err
	}
	rekeyed := 0
	for _, meta := range metas {
		if !s.protects(meta.Key.Kind) {
			continue
		}
		changed, err := s.rekeyKey(ctx, meta.Key, activeID)
		if err != nil {
			return rekeyed, err
		}
		if changed {
			rekeyed++
		}
	}
	return rekeyed, nil
}

func (s *Store) rekeyKey(ctx context.Context, key objstore.Key, activeID string) (bool, error) {
	for range maxRekeyCASRetries {
		rawObj, err := s.inner.Get(ctx, key)
		if errors.Is(err, objstore.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		opened, kid, err := s.openObject(ctx, rawObj)
		if err != nil {
			return false, err
		}
		if kid == activeID {
			return false, nil
		}
		sealed, err := s.sealObject(ctx, opened)
		if err != nil {
			return false, err
		}
		if rawObj.Lease > 0 {
			_, err = s.inner.PutWithLease(ctx, sealed, rawObj.Lease)
		} else {
			_, err = s.inner.Put(ctx, sealed)
		}
		if err == nil {
			return true, nil
		}
		if errors.Is(err, objstore.ErrConflict) && !objstore.IsNotFenced(err) {
			continue
		}
		return false, err
	}
	return false, objstore.ErrConflict
}
