package encrypted

import (
	"context"
	"errors"

	"github.com/fastabc/fastkit/cryptox"
	"github.com/fastabc/fastkit/objstore"
)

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
