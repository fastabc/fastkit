package encrypted

import (
	"context"
	"errors"

	"github.com/fastabc/fastkit/cryptox"
	"github.com/fastabc/fastkit/objstore"
)

// RekeyOptions controls bounded re-encryption passes.
type RekeyOptions struct {
	// MaxObjects stops after re-encrypting at most this many objects (0 = unbounded).
	MaxObjects int
}

// RekeyReport summarizes one RekeyWithReport pass.
type RekeyReport struct {
	Scanned int
	Rekeyed int
	Skipped int
}

// Rekey re-encrypts protected objects matching r whose ciphertext is not
// sealed under the current active keyID, using per-object CAS writes.
func (s *Store) Rekey(ctx context.Context, r objstore.Range) (int, error) {
	rep, err := s.RekeyWithReport(ctx, r, RekeyOptions{})
	return rep.Rekeyed, err
}

// RekeyWithReport re-encrypts protected objects matching r under opts and
// returns scanned/rekeyed/skipped counters.
func (s *Store) RekeyWithReport(ctx context.Context, r objstore.Range, opts RekeyOptions) (RekeyReport, error) {
	activeID, activeKey, err := s.keys.Active(ctx)
	clear(activeKey[:])
	if err != nil {
		return RekeyReport{}, err
	}
	if !cryptox.ValidKeyID(activeID) {
		return RekeyReport{}, cryptox.ErrInvalidKeyID
	}
	metas, err := objstore.ListMeta(ctx, s.inner, r)
	if err != nil {
		return RekeyReport{}, err
	}
	var rep RekeyReport
	for _, meta := range metas {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		if !s.protects(meta.Key.Kind) {
			continue
		}
		if opts.MaxObjects > 0 && rep.Rekeyed >= opts.MaxObjects {
			break
		}
		rep.Scanned++
		changed, err := s.rekeyKey(ctx, meta.Key, activeID)
		if err != nil {
			return rep, err
		}
		if changed {
			rep.Rekeyed++
		} else {
			rep.Skipped++
		}
	}
	return rep, nil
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
		if errors.Is(err, objstore.ErrConflict) && !objstore.IsFenceRejected(err) {
			continue
		}
		return false, err
	}
	return false, objstore.ErrConflict
}
