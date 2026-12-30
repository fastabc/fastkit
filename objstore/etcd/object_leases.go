package etcd

import (
	"context"
	"errors"
	"time"

	"github.com/fastabc/fastkit/objstore"
	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// GrantLease implements objstore.Store using native etcd leases.
func (s *Store) GrantLease(ctx context.Context, ttl time.Duration) (objstore.LeaseID, error) {
	ctx, done := s.requestContext(ctx)
	defer done()
	if ttl <= 0 {
		return 0, objstore.ErrInvalidLeaseTTL
	}
	resp, err := s.client.Grant(ctx, ttlSeconds(ttl))
	if err != nil {
		return 0, err
	}
	return objstore.LeaseID(resp.ID), nil
}

// KeepAlive implements objstore.Store via KeepAliveOnce, refreshing the TTL in
// etcd's lessor without touching MVCC or advancing ModRevision.
func (s *Store) KeepAlive(ctx context.Context, id objstore.LeaseID) error {
	ctx, done := s.requestContext(ctx)
	defer done()
	if id <= 0 {
		return objstore.ErrLeaseNotFound
	}
	resp, err := s.client.KeepAliveOnce(ctx, clientv3.LeaseID(id))
	if err != nil {
		if isEtcdLeaseNotFound(err) {
			return objstore.ErrLeaseNotFound
		}
		return err
	}
	if resp == nil || resp.TTL <= 0 {
		return objstore.ErrLeaseNotFound
	}
	return nil
}

// RevokeLease implements objstore.Store.
func (s *Store) RevokeLease(ctx context.Context, id objstore.LeaseID) error {
	ctx, done := s.requestContext(ctx)
	defer done()
	if id <= 0 {
		return objstore.ErrLeaseNotFound
	}
	if _, err := s.client.Revoke(ctx, clientv3.LeaseID(id)); err != nil {
		if isEtcdLeaseNotFound(err) {
			return objstore.ErrLeaseNotFound
		}
		return err
	}
	return nil
}

// PutWithLease implements objstore.Store.
func (s *Store) PutWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	return s.putObjectCore(ctx, obj, false, lease, nil, nil)
}

// CreateWithLease implements objstore.Store.
func (s *Store) CreateWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	return s.putObjectCore(ctx, obj, true, lease, nil, nil)
}

func (s fencedStore) verifyFence(ctx context.Context) error {
	ctx, done := s.requestContext(ctx)
	defer done()
	token, err := s.fenceToken(ctx)
	if err != nil {
		return err
	}
	resp, err := s.client.Get(ctx, s.leaseFenceKey(token.Name))
	if err != nil {
		return err
	}
	if len(resp.Kvs) > 0 && string(resp.Kvs[0].Value) == leaseFenceValue(token.Holder, token.Token) {
		return nil
	}
	return s.conflictError(ctx, token)
}

func (s fencedStore) GrantLease(ctx context.Context, ttl time.Duration) (objstore.LeaseID, error) {
	if err := s.verifyFence(ctx); err != nil {
		return 0, err
	}
	return s.Store.GrantLease(ctx, ttl)
}

// KeepAlive verifies active lease ownership against etcd before renewing.
func (s fencedStore) KeepAlive(ctx context.Context, id objstore.LeaseID) error {
	if err := s.verifyFence(ctx); err != nil {
		return err
	}
	return s.Store.KeepAlive(ctx, id)
}

func (s fencedStore) RevokeLease(ctx context.Context, id objstore.LeaseID) error {
	if err := s.verifyFence(ctx); err != nil {
		return err
	}
	return s.Store.RevokeLease(ctx, id)
}

func (s fencedStore) PutWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	return s.putFenced(ctx, obj, false, lease)
}

func (s fencedStore) CreateWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	return s.putFenced(ctx, obj, true, lease)
}

func isEtcdLeaseNotFound(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, rpctypes.ErrLeaseNotFound) || errors.Is(rpctypes.Error(err), rpctypes.ErrLeaseNotFound)
}
