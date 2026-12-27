package bbolt

import (
	"bytes"
	"context"
	"os"
	"time"

	"github.com/fastabc/fastkit/objstore"
	bolt "go.etcd.io/bbolt"
)

func (s *Store) GetLease(ctx context.Context, name string) (objstore.Lease, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Lease{}, err
	}
	if name == "" {
		return objstore.Lease{}, objstore.ErrInvalidLeaseRequest
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return objstore.Lease{}, os.ErrClosed
	}

	var out objstore.Lease
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(bucketNamedLeases).Get([]byte(name))
		if raw == nil {
			return objstore.ErrNotFound
		}
		var err error
		out, err = decodeNamedLease(raw)
		return err
	})
	return out, err
}

func (s *Store) AcquireLease(ctx context.Context, req objstore.LeaseRequest) (objstore.Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Lease{}, false, err
	}
	if err := req.Validate(); err != nil {
		return objstore.Lease{}, false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return objstore.Lease{}, false, os.ErrClosed
	}

	now := req.EffectiveTime()
	var out objstore.Lease
	var acquired bool
	var nextRev int64
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketNamedLeases)
		if raw := b.Get([]byte(req.Name)); raw != nil {
			prev, err := decodeNamedLease(raw)
			if err != nil {
				return err
			}
			if prev.Holder != req.Holder && prev.ExpiresAt.After(now) {
				out = prev
				acquired = false
				return nil
			}
		}
		var err error
		nextRev, err = bumpRevisionTx(tx)
		if err != nil {
			return err
		}
		next := objstore.Lease{
			Name:      req.Name,
			Holder:    req.Holder,
			Metadata:  req.Metadata,
			Token:     nextRev,
			ExpiresAt: now.Add(req.TTL),
			UpdatedAt: now,
		}
		raw, err := encodeNamedLease(next)
		if err != nil {
			return err
		}
		if err := b.Put([]byte(req.Name), raw); err != nil {
			return err
		}
		out = next
		acquired = true
		return nil
	})
	if err != nil {
		return objstore.Lease{}, false, err
	}
	if acquired {
		s.hub.advanceRevision(nextRev)
	}
	return out, acquired, nil
}

func (s *Store) RenewLease(ctx context.Context, req objstore.LeaseRequest) (objstore.Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Lease{}, false, err
	}
	if err := req.Validate(); err != nil {
		return objstore.Lease{}, false, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return objstore.Lease{}, false, os.ErrClosed
	}

	now := req.EffectiveTime()
	var out objstore.Lease
	var renewed bool
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketNamedLeases)
		raw := b.Get([]byte(req.Name))
		if raw == nil {
			return objstore.ErrNotFound
		}
		prev, err := decodeNamedLease(raw)
		if err != nil {
			return err
		}
		if prev.Holder != req.Holder || prev.Token != req.Token || !prev.ExpiresAt.After(now) {
			out = prev
			renewed = false
			return nil
		}
		next := prev
		next.ExpiresAt = now.Add(req.TTL)
		next.UpdatedAt = now
		next.Metadata = req.Metadata
		encoded, err := encodeNamedLease(next)
		if err != nil {
			return err
		}
		if err := b.Put([]byte(req.Name), encoded); err != nil {
			return err
		}
		out = next
		renewed = true
		return nil
	})
	return out, renewed, err
}

func (s *Store) ReleaseLease(ctx context.Context, req objstore.LeaseRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := req.ValidateIdentity(); err != nil {
		return err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return os.ErrClosed
	}

	var nextRev int64
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketNamedLeases)
		raw := b.Get([]byte(req.Name))
		if raw == nil {
			return objstore.ErrNotFound
		}
		prev, err := decodeNamedLease(raw)
		if err != nil {
			return err
		}
		if prev.Holder != req.Holder || prev.Token != req.Token {
			return objstore.ErrConflict
		}
		if err := b.Delete([]byte(req.Name)); err != nil {
			return err
		}
		nextRev, err = bumpRevisionTx(tx)
		return err
	})
	if err != nil {
		return err
	}
	s.hub.advanceRevision(nextRev)
	return nil
}

func checkFenceTx(tx *bolt.Tx, tok objstore.FenceToken, now time.Time) error {
	if tok.Name == "" || tok.Holder == "" || tok.Token <= 0 {
		return &objstore.FenceError{}
	}
	raw := tx.Bucket(bucketNamedLeases).Get([]byte(tok.Name))
	if raw == nil {
		return &objstore.FenceError{}
	}
	cur, err := decodeNamedLease(raw)
	if err != nil {
		return err
	}
	if !cur.ExpiresAt.After(now) {
		return &objstore.FenceError{}
	}
	if cur.Holder != tok.Holder || cur.Token != tok.Token {
		return &objstore.FenceError{Metadata: cur.Metadata}
	}
	return nil
}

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
	return f.Store.grantLeaseCore(ctx, ttl, &tok)
}

func (f fencedStore) KeepAlive(ctx context.Context, id objstore.LeaseID) error {
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.Store.keepAliveCore(ctx, id, &tok)
}

func (f fencedStore) RevokeLease(ctx context.Context, id objstore.LeaseID) error {
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.Store.revokeLeaseCore(ctx, id, &tok)
}

func (s *Store) grantLeaseCore(ctx context.Context, ttl time.Duration, token *objstore.FenceToken) (objstore.LeaseID, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if ttl <= 0 {
		return 0, objstore.ErrInvalidLeaseTTL
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return 0, os.ErrClosed
	}

	now := s.now()
	var id objstore.LeaseID
	err := s.db.Update(func(tx *bolt.Tx) error {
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
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return os.ErrClosed
	}

	now := s.now()
	return s.db.Update(func(tx *bolt.Tx) error {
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
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return os.ErrClosed
	}

	now := s.now()
	var batches []objstore.RevisionBatch
	err := s.db.Update(func(tx *bolt.Tx) error {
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
			batches = append(batches, objstore.RevisionBatch{Revision: nextRev, Events: ev})
		}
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

func sweepExpiredObjLeasesTx(tx *bolt.Tx, now time.Time) (objstore.RevisionBatch, error) {
	b := tx.Bucket(bucketObjLeases)
	var expired []objstore.LeaseID
	c := b.Cursor()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		_, exp, err := decodeObjLease(v)
		if err != nil {
			return objstore.RevisionBatch{}, err
		}
		if !exp.After(now) {
			id, err := decodeInt64BE(k)
			if err != nil {
				return objstore.RevisionBatch{}, err
			}
			expired = append(expired, objstore.LeaseID(id))
		}
	}
	if len(expired) == 0 {
		return objstore.RevisionBatch{}, nil
	}
	var allEvents []objstore.Event
	for _, id := range expired {
		ev, err := deleteLeaseAndObjectsTx(tx, id)
		if err != nil {
			return objstore.RevisionBatch{}, err
		}
		allEvents = append(allEvents, ev...)
	}
	if len(allEvents) == 0 {
		return objstore.RevisionBatch{}, nil
	}
	nextRev, err := bumpRevisionTx(tx)
	if err != nil {
		return objstore.RevisionBatch{}, err
	}
	for i := range allEvents {
		allEvents[i].Object.Revision = nextRev
	}
	return objstore.RevisionBatch{Revision: nextRev, Events: allEvents}, nil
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

func (s *Store) sweepOnce() {
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return
	}
	now := s.now()
	// Quick read-only check so idle periods do not touch disk or take write locks.
	hasExpired := false
	_ = s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bucketObjLeases).Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			_, exp, err := decodeObjLease(v)
			if err == nil && !exp.After(now) {
				hasExpired = true
				break
			}
		}
		return nil
	})
	if !hasExpired {
		s.mu.RUnlock()
		return
	}
	var batch objstore.RevisionBatch
	err := s.db.Update(func(tx *bolt.Tx) error {
		var sErr error
		batch, sErr = sweepExpiredObjLeasesTx(tx, now)
		return sErr
	})
	s.mu.RUnlock()
	if err == nil && len(batch.Events) > 0 {
		s.hub.publish(batch)
	}
}
