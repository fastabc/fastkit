package bbolt

import (
	"context"

	"github.com/fastabc/fastkit/objstore"
	bolt "go.etcd.io/bbolt"
)

func (s *Store) Put(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	return s.putCore(ctx, obj, false, 0, nil)
}

func (s *Store) Create(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	return s.putCore(ctx, obj, true, 0, nil)
}

func (s *Store) PutWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	return s.putCore(ctx, obj, false, lease, nil)
}

func (s *Store) CreateWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	return s.putCore(ctx, obj, true, lease, nil)
}

func (s *Store) Delete(ctx context.Context, key objstore.Key) error {
	return s.deleteCore(ctx, key, 0, false, nil)
}

func (s *Store) DeleteIfRevision(ctx context.Context, key objstore.Key, rev int64) error {
	if rev <= 0 {
		return objstore.ErrConflict
	}
	return s.deleteCore(ctx, key, rev, true, nil)
}

func (s *Store) DeleteBatch(ctx context.Context, keys []objstore.Key) (int, error) {
	return s.deleteBatchCore(ctx, keys, nil)
}

func (s *Store) Apply(ctx context.Context, changes []objstore.Change) (int64, error) {
	return s.applyCore(ctx, changes, nil)
}

func (f fencedStore) Put(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	return f.putCore(ctx, obj, false, 0, &tok)
}

func (f fencedStore) Create(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	return f.putCore(ctx, obj, true, 0, &tok)
}

func (f fencedStore) PutWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	return f.putCore(ctx, obj, false, lease, &tok)
}

func (f fencedStore) CreateWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	return f.putCore(ctx, obj, true, lease, &tok)
}

func (f fencedStore) Delete(ctx context.Context, key objstore.Key) error {
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.deleteCore(ctx, key, 0, false, &tok)
}

func (f fencedStore) DeleteIfRevision(ctx context.Context, key objstore.Key, rev int64) error {
	if rev <= 0 {
		return objstore.ErrConflict
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.deleteCore(ctx, key, rev, true, &tok)
}

func (f fencedStore) DeleteBatch(ctx context.Context, keys []objstore.Key) (int, error) {
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return 0, err
	}
	return f.deleteBatchCore(ctx, keys, &tok)
}

func (f fencedStore) Apply(ctx context.Context, changes []objstore.Change) (int64, error) {
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return 0, err
	}
	return f.applyCore(ctx, changes, &tok)
}

func (s *Store) putCore(ctx context.Context, obj objstore.Object, createOnly bool, lease objstore.LeaseID, token *objstore.FenceToken) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	if err := obj.Key.Validate(); err != nil {
		return objstore.Object{}, err
	}
	if (createOnly && obj.Revision != 0) || obj.Revision < 0 {
		return objstore.Object{}, objstore.ErrConflict
	}
	if lease < 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	ch := objstore.Change{
		Object:        obj.Clone(),
		Unconditional: !createOnly && obj.Revision == 0,
	}
	ch.Object.Key = ch.Object.Key.Normalized()
	ch.Object.Lease = lease
	var saved objstore.Object
	rev, err := s.applyWithHook(ctx, []objstore.Change{ch}, token, func(o objstore.Object) {
		saved = o
	})
	if err != nil {
		return objstore.Object{}, err
	}
	saved.Revision = rev
	return saved.Clone(), nil
}

func (s *Store) deleteCore(ctx context.Context, key objstore.Key, rev int64, checkRev bool, token *objstore.FenceToken) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := key.Validate(); err != nil {
		return err
	}
	norm := key.Normalized()
	ek := encodeObjectKey(norm)
	return s.commitObjects(ctx, token, func(tx *bolt.Tx, p *publication) error {
		rawMeta := tx.Bucket(bucketObjMeta).Get(ek)
		if rawMeta == nil {
			if checkRev {
				return objstore.ErrConflict
			}
			return objstore.ErrNotFound
		}
		meta, err := decodeMeta(norm, rawMeta)
		if err != nil {
			return err
		}
		if checkRev && meta.Revision != rev {
			return objstore.ErrConflict
		}
		nextRev, err := bumpRevisionTx(tx)
		if err != nil {
			return err
		}
		if err := deleteObjectTx(tx, ek, meta.Lease); err != nil {
			return err
		}
		p.batches = append(p.batches, objstore.RevisionBatch{
			Revision: nextRev,
			Events: []objstore.Event{{
				Type:   objstore.EventDelete,
				Object: objstore.Object{Key: norm, Revision: nextRev},
			}},
		})
		return nil
	})
}

func (s *Store) deleteBatchCore(ctx context.Context, keys []objstore.Key, token *objstore.FenceToken) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	for _, k := range keys {
		if err := k.Validate(); err != nil {
			return 0, err
		}
	}
	removed := 0
	err := s.commitObjects(ctx, token, func(tx *bolt.Tx, p *publication) error {
		if len(keys) == 0 {
			return nil
		}
		seen := make(map[objstore.Key]struct{}, len(keys))
		var events []objstore.Event
		for _, k := range keys {
			norm := k.Normalized()
			if _, dup := seen[norm]; dup {
				continue
			}
			seen[norm] = struct{}{}
			ek := encodeObjectKey(norm)
			rawMeta := tx.Bucket(bucketObjMeta).Get(ek)
			if rawMeta == nil {
				continue
			}
			meta, err := decodeMeta(norm, rawMeta)
			if err != nil {
				return err
			}
			if err := deleteObjectTx(tx, ek, meta.Lease); err != nil {
				return err
			}
			removed++
			events = append(events, objstore.Event{
				Type:   objstore.EventDelete,
				Object: objstore.Object{Key: norm},
			})
		}
		if removed > 0 {
			nextRev, err := bumpRevisionTx(tx)
			if err != nil {
				return err
			}
			for i := range events {
				events[i].Object.Revision = nextRev
			}
			p.batches = append(p.batches, objstore.RevisionBatch{Revision: nextRev, Events: events})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	return removed, nil
}

func (s *Store) applyCore(ctx context.Context, changes []objstore.Change, token *objstore.FenceToken) (int64, error) {
	return s.applyWithHook(ctx, changes, token, nil)
}

func (s *Store) applyWithHook(
	ctx context.Context,
	changes []objstore.Change,
	token *objstore.FenceToken,
	onSaved func(objstore.Object),
) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := objstore.ValidateChanges(changes); err != nil {
		return 0, err
	}
	if s.readOnly {
		return s.checkReadSet(ctx, changes, token)
	}
	var rev int64
	err := s.commitObjects(ctx, token, func(tx *bolt.Tx, p *publication) error {
		err := p.apply(tx, changes, onSaved)
		rev = p.revision
		return err
	})
	if err != nil {
		return 0, err
	}
	return rev, nil
}

func (p *publication) apply(tx *bolt.Tx, changes []objstore.Change, onSaved func(objstore.Object)) error {
	// Phase 1: Verify every precondition and target object lease before any mutation.
	prevMeta := make([]*objstore.ObjectMeta, len(changes))
	hasMutation := false
	for i, ch := range changes {
		norm := ch.Object.Key.Normalized()
		ek := encodeObjectKey(norm)
		var curRev int64
		if rawMeta := tx.Bucket(bucketObjMeta).Get(ek); rawMeta != nil {
			m, err := decodeMeta(norm, rawMeta)
			if err != nil {
				return err
			}
			prevMeta[i] = &m
			curRev = m.Revision
		}
		if !ch.Unconditional && curRev != ch.Object.Revision {
			return objstore.ErrConflict
		}
		if ch.CheckOnly {
			continue
		}
		if !ch.Delete && ch.Object.Lease > 0 {
			if isObjLeaseExpiredTx(tx, ch.Object.Lease, p.now) {
				return objstore.ErrLeaseNotFound
			}
		}
		if ch.Delete && prevMeta[i] == nil {
			continue
		}
		hasMutation = true
	}

	if !hasMutation {
		rev, err := readRevisionTx(tx)
		if err != nil {
			return err
		}
		p.revision = rev
		return nil
	}

	nextRev, err := bumpRevisionTx(tx)
	if err != nil {
		return err
	}
	p.revision = nextRev

	// Phase 2: Commit all puts and deletes atomically at nextRev.
	var events []objstore.Event
	for i, ch := range changes {
		if ch.CheckOnly {
			continue
		}
		norm := ch.Object.Key.Normalized()
		ek := encodeObjectKey(norm)
		var oldLease objstore.LeaseID
		if prevMeta[i] != nil {
			oldLease = prevMeta[i].Lease
		}
		if ch.Delete {
			if prevMeta[i] == nil {
				continue
			}
			if err := deleteObjectTx(tx, ek, oldLease); err != nil {
				return err
			}
			events = append(events, objstore.Event{
				Type:   objstore.EventDelete,
				Object: objstore.Object{Key: norm, Revision: nextRev},
			})
			continue
		}
		saved := ch.Object.Clone()
		saved.Key = norm
		saved.Revision = nextRev
		saved.UpdatedAt = p.now
		metaBytes, err := encodeMeta(saved.Meta())
		if err != nil {
			return err
		}
		recBytes := encodeObjectRecord(metaBytes, saved.Data)
		if oldLease > 0 && oldLease != saved.Lease {
			if err := tx.Bucket(bucketObjLeaseKeys).Delete(encodeLeaseKeyLink(oldLease, ek)); err != nil {
				return err
			}
		}
		if saved.Lease > 0 && saved.Lease != oldLease {
			if err := tx.Bucket(bucketObjLeaseKeys).Put(encodeLeaseKeyLink(saved.Lease, ek), nil); err != nil {
				return err
			}
		}
		if err := tx.Bucket(bucketObjMeta).Put(ek, metaBytes); err != nil {
			return err
		}
		if err := tx.Bucket(bucketObjects).Put(ek, recBytes); err != nil {
			return err
		}
		if onSaved != nil {
			onSaved(saved)
		}
		events = append(events, objstore.Event{
			Type:   objstore.EventPut,
			Object: saved,
		})
	}
	if len(events) > 0 {
		p.batches = append(p.batches, objstore.RevisionBatch{Revision: nextRev, Events: events})
	}
	return nil
}

func readRevisionTx(tx *bolt.Tx) (int64, error) {
	return decodeInt64BE(tx.Bucket(bucketMeta).Get(metaRevKey))
}

func bumpRevisionTx(tx *bolt.Tx) (int64, error) {
	cur, err := readRevisionTx(tx)
	if err != nil {
		return 0, err
	}
	next := cur + 1
	if err := tx.Bucket(bucketMeta).Put(metaRevKey, encodeInt64BE(next)); err != nil {
		return 0, err
	}
	return next, nil
}

func deleteObjectTx(tx *bolt.Tx, ek []byte, lease objstore.LeaseID) error {
	if lease > 0 {
		if err := tx.Bucket(bucketObjLeaseKeys).Delete(encodeLeaseKeyLink(lease, ek)); err != nil {
			return err
		}
	}
	if err := tx.Bucket(bucketObjMeta).Delete(ek); err != nil {
		return err
	}
	return tx.Bucket(bucketObjects).Delete(ek)
}
