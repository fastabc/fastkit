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

// checkReadSet compares all assertions against one physical read transaction.
// Expired lease bindings are invisible, but no cleanup is persisted.
func (s *Store) checkReadSet(ctx context.Context, changes []objstore.Change, token *objstore.FenceToken) (int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return 0, os.ErrClosed
	}
	var rev int64
	err := s.db.View(func(tx *bolt.Tx) error {
		now := s.now()
		if token != nil {
			if err := checkFenceTx(tx, *token, now); err != nil {
				return err
			}
		}
		for _, ch := range changes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !ch.CheckOnly {
				return objstore.ErrReadOnly
			}
			got, err := visibleRevisionTx(tx, ch.Object.Key.Normalized(), now)
			if err != nil {
				return err
			}
			if got != ch.Object.Revision {
				return objstore.ErrConflict
			}
		}
		var err error
		rev, err = readRevisionTx(tx)
		return err
	})
	return rev, err
}

func visibleRevisionTx(tx *bolt.Tx, k objstore.Key, now time.Time) (int64, error) {
	raw := tx.Bucket(bucketObjMeta).Get(encodeObjectKey(k))
	if raw == nil {
		return 0, nil
	}
	m, err := decodeMeta(k, raw)
	if err != nil {
		return 0, err
	}
	if m.Lease > 0 {
		lease := tx.Bucket(bucketObjLeases).Get(encodeInt64BE(int64(m.Lease)))
		if lease == nil {
			return 0, nil
		}
		_, exp, err := decodeObjLease(lease)
		if err != nil {
			return 0, err
		}
		if !exp.After(now) {
			return 0, nil
		}
	}
	return m.Revision, nil
}
