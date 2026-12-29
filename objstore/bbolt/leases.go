package bbolt

import (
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
	var out objstore.Lease
	var acquired bool
	err := s.commit(ctx, func(tx *bolt.Tx, p *publication) error {
		now := req.EffectiveTime()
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
		p.revision, err = bumpRevisionTx(tx)
		if err != nil {
			return err
		}
		next := objstore.Lease{
			Name:      req.Name,
			Holder:    req.Holder,
			Metadata:  req.Metadata,
			Token:     p.revision,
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

	return out, acquired, nil
}

func (s *Store) RenewLease(ctx context.Context, req objstore.LeaseRequest) (objstore.Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Lease{}, false, err
	}
	if err := req.Validate(); err != nil {
		return objstore.Lease{}, false, err
	}
	var out objstore.Lease
	var renewed bool
	err := s.commit(ctx, func(tx *bolt.Tx, p *publication) error {
		now := req.EffectiveTime()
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
	return s.commit(ctx, func(tx *bolt.Tx, p *publication) error {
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
		p.revision, err = bumpRevisionTx(tx)
		return err
	})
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
