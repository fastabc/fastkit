package bbolt

import (
	"bytes"
	"context"
	"os"
	"time"

	"github.com/fastabc/fastkit/objstore"
	bolt "go.etcd.io/bbolt"
)

func (s *Store) Get(ctx context.Context, key objstore.Key) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	if err := key.Validate(); err != nil {
		return objstore.Object{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return objstore.Object{}, os.ErrClosed
	}

	norm := key.Normalized()
	ek := encodeObjectKey(norm)
	now := s.now()
	var out objstore.Object
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(bucketObjects).Get(ek)
		if raw == nil {
			return objstore.ErrNotFound
		}
		obj, err := decodeObjectRecord(norm, raw)
		if err != nil {
			return err
		}
		if obj.Lease > 0 && isObjLeaseExpiredTx(tx, obj.Lease, now) {
			return objstore.ErrNotFound
		}
		out = obj
		return nil
	})
	return out, err
}

func (s *Store) List(ctx context.Context, r objstore.Range) ([]objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, os.ErrClosed
	}

	now := s.now()
	var out []objstore.Object
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		out, err = listRangeTx(tx, r, now)
		return err
	})
	return out, err
}

func (s *Store) ListMeta(ctx context.Context, r objstore.Range) ([]objstore.ObjectMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, os.ErrClosed
	}

	now := s.now()
	var out []objstore.ObjectMeta
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		out, err = listMetaRangeTx(tx, r, now)
		return err
	})
	return out, err
}

func (s *Store) View(ctx context.Context, ranges []objstore.Range) (objstore.View, error) {
	if err := ctx.Err(); err != nil {
		return objstore.View{}, err
	}
	for _, r := range ranges {
		if err := r.Validate(); err != nil {
			return objstore.View{}, err
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return objstore.View{}, os.ErrClosed
	}

	now := s.now()
	view := objstore.View{Objects: make(map[objstore.Range][]objstore.Object, len(ranges))}
	err := s.db.View(func(tx *bolt.Tx) error {
		rev, err := readRevisionTx(tx)
		if err != nil {
			return err
		}
		view.Revision = rev
		for _, r := range ranges {
			objs, err := listRangeTx(tx, r, now)
			if err != nil {
				return err
			}
			view.Objects[r] = objs
		}
		return nil
	})
	return view, err
}

func listRangeTx(tx *bolt.Tx, r objstore.Range, now time.Time) ([]objstore.Object, error) {
	srcBucket := tx.Bucket(bucketObjects)
	if r.KeysOnly {
		srcBucket = tx.Bucket(bucketObjMeta)
	}
	c := srcBucket.Cursor()
	prefix := rangeSeekPrefix(r)
	var k, v []byte
	if prefix != nil {
		k, v = c.Seek(prefix)
	} else {
		k, v = c.First()
	}
	out := make([]objstore.Object, 0)
	for ; k != nil; k, v = c.Next() {
		if prefix != nil && !bytes.HasPrefix(k, prefix) {
			break
		}
		key, ok := decodeObjectKey(k)
		if !ok {
			return nil, errCorruptRecord
		}
		if !r.Matches(key) {
			continue
		}
		if r.KeysOnly {
			meta, err := decodeMeta(key, v)
			if err != nil {
				return nil, err
			}
			if meta.Lease > 0 && isObjLeaseExpiredTx(tx, meta.Lease, now) {
				continue
			}
			out = append(out, objstore.Object{Key: meta.Key, Revision: meta.Revision})
		} else {
			obj, err := decodeObjectRecord(key, v)
			if err != nil {
				return nil, err
			}
			if obj.Lease > 0 && isObjLeaseExpiredTx(tx, obj.Lease, now) {
				continue
			}
			out = append(out, obj)
		}
		if r.Limit > 0 && len(out) >= r.Limit {
			break
		}
	}
	return out, nil
}

func listMetaRangeTx(tx *bolt.Tx, r objstore.Range, now time.Time) ([]objstore.ObjectMeta, error) {
	c := tx.Bucket(bucketObjMeta).Cursor()
	prefix := rangeSeekPrefix(r)
	var k, v []byte
	if prefix != nil {
		k, v = c.Seek(prefix)
	} else {
		k, v = c.First()
	}
	out := make([]objstore.ObjectMeta, 0)
	for ; k != nil; k, v = c.Next() {
		if prefix != nil && !bytes.HasPrefix(k, prefix) {
			break
		}
		key, ok := decodeObjectKey(k)
		if !ok {
			return nil, errCorruptRecord
		}
		if !r.Matches(key) {
			continue
		}
		meta, err := decodeMeta(key, v)
		if err != nil {
			return nil, err
		}
		if meta.Lease > 0 && isObjLeaseExpiredTx(tx, meta.Lease, now) {
			continue
		}
		if r.KeysOnly {
			out = append(out, objstore.ObjectMeta{Key: meta.Key, Revision: meta.Revision})
		} else {
			out = append(out, meta)
		}
		if r.Limit > 0 && len(out) >= r.Limit {
			break
		}
	}
	return out, nil
}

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
	return f.Store.putCore(ctx, obj, false, 0, &tok)
}

func (f fencedStore) Create(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	return f.Store.putCore(ctx, obj, true, 0, &tok)
}

func (f fencedStore) PutWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	return f.Store.putCore(ctx, obj, false, lease, &tok)
}

func (f fencedStore) CreateWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	return f.Store.putCore(ctx, obj, true, lease, &tok)
}

func (f fencedStore) Delete(ctx context.Context, key objstore.Key) error {
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.Store.deleteCore(ctx, key, 0, false, &tok)
}

func (f fencedStore) DeleteIfRevision(ctx context.Context, key objstore.Key, rev int64) error {
	if rev <= 0 {
		return objstore.ErrConflict
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.Store.deleteCore(ctx, key, rev, true, &tok)
}

func (f fencedStore) DeleteBatch(ctx context.Context, keys []objstore.Key) (int, error) {
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return 0, err
	}
	return f.Store.deleteBatchCore(ctx, keys, &tok)
}

func (f fencedStore) Apply(ctx context.Context, changes []objstore.Change) (int64, error) {
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return 0, err
	}
	return f.Store.applyCore(ctx, changes, &tok)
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
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return os.ErrClosed
	}

	norm := key.Normalized()
	ek := encodeObjectKey(norm)
	now := s.now()
	var batches []objstore.RevisionBatch
	err := s.db.Update(func(tx *bolt.Tx) error {
		expiredBatch, err := sweepExpiredObjLeasesTx(tx, now)
		if err != nil {
			return err
		}
		if len(expiredBatch.Events) > 0 {
			batches = append(batches, expiredBatch)
		}
		if token != nil {
			if err := checkFenceTx(tx, *token, now); err != nil {
				return err
			}
		}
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
		batches = append(batches, objstore.RevisionBatch{
			Revision: nextRev,
			Events: []objstore.Event{{
				Type:   objstore.EventDelete,
				Object: objstore.Object{Key: norm, Revision: nextRev},
			}},
		})
		return nil
	})
	if err != nil {
		return err
	}
	for _, b := range batches {
		s.hub.publish(b)
	}
	return nil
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
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return 0, os.ErrClosed
	}

	now := s.now()
	var batches []objstore.RevisionBatch
	removed := 0
	err := s.db.Update(func(tx *bolt.Tx) error {
		expiredBatch, err := sweepExpiredObjLeasesTx(tx, now)
		if err != nil {
			return err
		}
		if len(expiredBatch.Events) > 0 {
			batches = append(batches, expiredBatch)
		}
		if token != nil {
			if err := checkFenceTx(tx, *token, now); err != nil {
				return err
			}
		}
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
			batches = append(batches, objstore.RevisionBatch{Revision: nextRev, Events: events})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, b := range batches {
		s.hub.publish(b)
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
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return 0, os.ErrClosed
	}

	now := s.now()
	var batches []objstore.RevisionBatch
	var outRev int64
	err := s.db.Update(func(tx *bolt.Tx) error {
		expiredBatch, err := sweepExpiredObjLeasesTx(tx, now)
		if err != nil {
			return err
		}
		if len(expiredBatch.Events) > 0 {
			batches = append(batches, expiredBatch)
		}
		if token != nil {
			if err := checkFenceTx(tx, *token, now); err != nil {
				return err
			}
		}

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
				if isObjLeaseExpiredTx(tx, ch.Object.Lease, now) {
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
			outRev = rev
			return nil
		}

		nextRev, err := bumpRevisionTx(tx)
		if err != nil {
			return err
		}
		outRev = nextRev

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
			saved.UpdatedAt = now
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
			batches = append(batches, objstore.RevisionBatch{Revision: nextRev, Events: events})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, b := range batches {
		s.hub.publish(b)
	}
	return outRev, nil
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
