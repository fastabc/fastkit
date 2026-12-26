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
	token, err := s.fenceToken(ctx)
	if err != nil {
		return err
	}
	lease, err := s.GetLease(ctx, token.Name)
	if err != nil {
		if errors.Is(err, objstore.ErrNotFound) {
			return &objstore.FenceError{}
		}
		return err
	}
	if lease.Holder != token.Holder || lease.Token != token.Token {
		return &objstore.FenceError{Metadata: lease.Metadata}
	}
	return nil
}

func (s fencedStore) GrantLease(ctx context.Context, ttl time.Duration) (objstore.LeaseID, error) {
	if err := s.verifyFence(ctx); err != nil {
		return 0, err
	}
	return s.Store.GrantLease(ctx, ttl)
}

// KeepAlive validates the local fence token before forwarding KeepAliveOnce.
func (s fencedStore) KeepAlive(ctx context.Context, id objstore.LeaseID) error {
	if _, err := s.fenceToken(ctx); err != nil {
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
