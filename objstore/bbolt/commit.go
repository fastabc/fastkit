package bbolt

import (
	"context"
	"os"
	"time"

	"github.com/fastabc/fastkit/objstore"
	bolt "go.etcd.io/bbolt"
)

type publication struct {
	now      time.Time
	expiry   expiryHint
	batches  []objstore.RevisionBatch
	revision int64 // result of Apply or a named lease change
}

// commit serializes Update through publication. bbolt releases its writer
// before running OnCommit handlers, so even a handler alone cannot order
// notifications. Readers may already see the commit before the hub does.
func (s *Store) commit(ctx context.Context, build func(*bolt.Tx, *publication) error) error {
	var stops []func() bool
	defer func() {
		for _, stop := range stops {
			stop()
		}
	}()
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return os.ErrClosed
	}
	if s.readOnly {
		return objstore.ErrReadOnly
	}
	if err := s.writer.Acquire(ctx); err != nil {
		return err
	}
	defer s.writer.Release()
	p := publication{now: s.now(), expiry: s.expiry}
	// Background polling avoids empty writable transactions. On reopen
	// the first complete scan re-establishes the in-memory lower bound.
	if build == nil {
		if !p.expiry.due(p.now) {
			return nil
		}
		var expired []objstore.LeaseID
		err := s.db.View(func(tx *bolt.Tx) error {
			var err error
			expired, err = p.scanExpired(tx, decodeObjLease)
			return err
		})
		if err != nil {
			s.expiry = expiryHint{}
			return err
		}
		if len(expired) == 0 {
			s.expiry = p.expiry
			return nil
		}
		build = func(tx *bolt.Tx, p *publication) error { return p.deleteExpired(tx, expired) }
	}
	err := s.db.Update(func(tx *bolt.Tx) error {
		return build(tx, &p)
	})
	if err != nil {
		s.expiry = expiryHint{}
		return err
	}
	s.expiry = p.expiry
	for _, b := range p.batches {
		stops = s.hub.publish(b, stops)
	}
	if p.revision != 0 && len(p.batches) == 0 {
		s.hub.advanceRevision(p.revision)
	}
	return nil
}

// Object writes sweep before fence and precondition checks. Rollback
// discards both the sweep and the requested mutation.
func (s *Store) commitObjects(ctx context.Context, token *objstore.FenceToken, build func(*bolt.Tx, *publication) error) error {
	return s.commit(ctx, func(tx *bolt.Tx, p *publication) error {
		if err := p.sweep(tx); err != nil {
			return err
		}
		if token != nil {
			if err := checkFenceTx(tx, *token, p.now); err != nil {
				return err
			}
		}
		return build(tx, p)
	})
}
