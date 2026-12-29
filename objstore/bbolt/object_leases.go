package bbolt

import (
	"bytes"
	"context"
	"time"

	"github.com/fastabc/fastkit/objstore"
	bolt "go.etcd.io/bbolt"
)

func (s *Store) GrantLease(ctx context.Context, ttl time.Duration) (objstore.LeaseID, error) {
	return s.grantLeaseCore(ctx, ttl, nil)
}

func (s *Store) KeepAlive(ctx context.Context, id objstore.LeaseID) error {
	return s.keepAliveCore(ctx, id, nil)
}

func (s *Store) RevokeLease(ctx context.Context, id objstore.LeaseID) error {
	return s.revokeLeaseCore(ctx, id, nil)
}

func (f fencedStore) GrantLease(ctx context.Context, ttl time.Duration) (objstore.LeaseID, error) {
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return 0, err
	}
	return f.grantLeaseCore(ctx, ttl, &tok)
}

func (f fencedStore) KeepAlive(ctx context.Context, id objstore.LeaseID) error {
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.keepAliveCore(ctx, id, &tok)
}

func (f fencedStore) RevokeLease(ctx context.Context, id objstore.LeaseID) error {
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.revokeLeaseCore(ctx, id, &tok)
}

func (s *Store) grantLeaseCore(ctx context.Context, ttl time.Duration, token *objstore.FenceToken) (objstore.LeaseID, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if ttl <= 0 {
		return 0, objstore.ErrInvalidLeaseTTL
	}
	var id objstore.LeaseID
	err := s.commit(ctx, func(tx *bolt.Tx, p *publication) error {
		now := p.now
		if token != nil {
			if err := checkFenceTx(tx, *token, now); err != nil {
				return err
			}
		}
		meta := tx.Bucket(bucketMeta)
		cur, err := decodeInt64BE(meta.Get(metaLeaseSeq))
		if err != nil {
			return err
		}
		next := cur + 1
		if err := meta.Put(metaLeaseSeq, encodeInt64BE(next)); err != nil {
			return err
		}
		raw, err := encodeObjLease(ttl, now.Add(ttl))
		if err != nil {
			return err
		}
		if err := tx.Bucket(bucketObjLeases).Put(encodeInt64BE(next), raw); err != nil {
			return err
		}
		p.expiry.includeStored(now.Add(ttl))
		id = objstore.LeaseID(next)
		return nil
	})
	return id, err
}

func (s *Store) keepAliveCore(ctx context.Context, id objstore.LeaseID, token *objstore.FenceToken) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id <= 0 {
		return objstore.ErrLeaseNotFound
	}
	return s.commit(ctx, func(tx *bolt.Tx, p *publication) error {
		now := p.now
		if token != nil {
			if err := checkFenceTx(tx, *token, now); err != nil {
				return err
			}
		}
		b := tx.Bucket(bucketObjLeases)
		key := encodeInt64BE(int64(id))
		raw := b.Get(key)
		if raw == nil {
			return objstore.ErrLeaseNotFound
		}
		ttl, exp, err := decodeObjLease(raw)
		if err != nil {
			return err
		}
		if !exp.After(now) {
			return objstore.ErrLeaseNotFound
		}
		updated, err := encodeObjLease(ttl, now.Add(ttl))
		if err != nil {
			return err
		}
		p.expiry.includeStored(now.Add(ttl))
		return b.Put(key, updated)
	})
}

func (s *Store) revokeLeaseCore(ctx context.Context, id objstore.LeaseID, token *objstore.FenceToken) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id <= 0 {
		return objstore.ErrLeaseNotFound
	}
	return s.commit(ctx, func(tx *bolt.Tx, p *publication) error {
		now := p.now
		if token != nil {
			if err := checkFenceTx(tx, *token, now); err != nil {
				return err
			}
		}
		b := tx.Bucket(bucketObjLeases)
		key := encodeInt64BE(int64(id))
		raw := b.Get(key)
		if raw == nil {
			return objstore.ErrLeaseNotFound
		}
		_, exp, err := decodeObjLease(raw)
		if err != nil {
			return err
		}
		if !exp.After(now) {
			return objstore.ErrLeaseNotFound
		}
		ev, err := deleteLeaseAndObjectsTx(tx, id)
		if err != nil {
			return err
		}
		if len(ev) > 0 {
			nextRev, err := bumpRevisionTx(tx)
			if err != nil {
				return err
			}
			for i := range ev {
				ev[i].Object.Revision = nextRev
			}
			p.batches = append(p.batches, objstore.RevisionBatch{Revision: nextRev, Events: ev})
		}
		return nil
	})
}

func isObjLeaseExpiredTx(tx *bolt.Tx, id objstore.LeaseID, now time.Time) bool {
	if id <= 0 {
		return true
	}
	raw := tx.Bucket(bucketObjLeases).Get(encodeInt64BE(int64(id)))
	if raw == nil {
		return true
	}
	_, exp, err := decodeObjLease(raw)
	if err != nil {
		return true
	}
	return !exp.After(now)
}

func deleteLeaseAndObjectsTx(tx *bolt.Tx, id objstore.LeaseID) ([]objstore.Event, error) {
	prefix := encodeInt64BE(int64(id))
	if err := tx.Bucket(bucketObjLeases).Delete(prefix); err != nil {
		return nil, err
	}
	links := tx.Bucket(bucketObjLeaseKeys)
	c := links.Cursor()
	var keysToDelete [][]byte
	for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
		cp := append([]byte(nil), k...)
		keysToDelete = append(keysToDelete, cp)
	}
	var events []objstore.Event
	for _, linkKey := range keysToDelete {
		if err := links.Delete(linkKey); err != nil {
			return nil, err
		}
		ek := linkKey[8:]
		if tx.Bucket(bucketObjMeta).Get(ek) == nil {
			continue
		}
		if err := tx.Bucket(bucketObjMeta).Delete(ek); err != nil {
			return nil, err
		}
		if err := tx.Bucket(bucketObjects).Delete(ek); err != nil {
			return nil, err
		}
		if objKey, ok := decodeObjectKey(ek); ok {
			events = append(events, objstore.Event{
				Type:   objstore.EventDelete,
				Object: objstore.Object{Key: objKey},
			})
		}
	}
	return events, nil
}

func (s *Store) runLeaseSweeper(interval time.Duration) {
	defer close(s.sweepDone)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopSweep:
			return
		case <-ticker.C:
			s.sweepOnce()
		}
	}
}

func (s *Store) sweepOnce() { _ = s.commit(context.Background(), nil) }
