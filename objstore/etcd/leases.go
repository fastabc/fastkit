package etcd

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/fastabc/fastkit/objstore"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// GetLease implements objstore.LeaseStore.
func (s *Store) GetLease(ctx context.Context, name string) (objstore.Lease, error) {
	if name == "" {
		return objstore.Lease{}, objstore.ErrInvalidLeaseRequest
	}
	resp, err := s.client.Get(ctx, s.leaseKey(name))
	if err != nil {
		return objstore.Lease{}, err
	}
	if len(resp.Kvs) == 0 {
		return objstore.Lease{}, objstore.ErrNotFound
	}
	return decodeLeaseValue(resp.Kvs[0].Value)
}

// AcquireLease implements objstore.LeaseStore. Ownership expiry is strictly
// governed by etcd's server-side Raft lease TTL rather than client wall clocks.
func (s *Store) AcquireLease(ctx context.Context, req objstore.LeaseRequest) (objstore.Lease, bool, error) {
	if err := req.Validate(); err != nil {
		return objstore.Lease{}, false, err
	}
	now := req.EffectiveTime()
	key := s.leaseKey(req.Name)
	current, modRevision, err := s.getLeaseWithRevision(ctx, key)
	if err != nil && !errors.Is(err, objstore.ErrNotFound) {
		return objstore.Lease{}, false, err
	}
	if err == nil && current.Holder != req.Holder {
		return current, false, nil
	}
	oldToken := current.Token

	grant, err := s.client.Grant(ctx, ttlSeconds(req.TTL))
	if err != nil {
		return objstore.Lease{}, false, err
	}
	next := objstore.Lease{
		Name:      req.Name,
		Holder:    req.Holder,
		Metadata:  req.Metadata,
		Token:     int64(grant.ID),
		ExpiresAt: now.Add(req.TTL),
		UpdatedAt: now,
	}
	value, err := json.Marshal(storedLease(next))
	if err != nil {
		_, _ = s.client.Revoke(ctx, grant.ID)
		return objstore.Lease{}, false, err
	}
	fenceKey := s.leaseFenceKey(req.Name)
	cmp := clientv3.Compare(clientv3.CreateRevision(key), "=", 0)
	if modRevision != 0 {
		cmp = clientv3.Compare(clientv3.ModRevision(key), "=", modRevision)
	}
	txn, err := s.client.Txn(ctx).If(cmp).Then(
		clientv3.OpPut(key, string(value), clientv3.WithLease(grant.ID)),
		clientv3.OpPut(fenceKey, leaseFenceValue(next.Holder, next.Token), clientv3.WithLease(grant.ID)),
	).Commit()
	if err != nil {
		_, _ = s.client.Revoke(ctx, grant.ID)
		return objstore.Lease{}, false, err
	}
	if !txn.Succeeded {
		_, _ = s.client.Revoke(ctx, grant.ID)
		return objstore.Lease{}, false, objstore.ErrConflict
	}
	if oldToken != 0 && oldToken != next.Token {
		_, _ = s.client.Revoke(ctx, clientv3.LeaseID(oldToken))
	}
	return next, true, nil
}

// RenewLease implements objstore.LeaseStore using etcd's server-side KeepAliveOnce.
func (s *Store) RenewLease(ctx context.Context, req objstore.LeaseRequest) (objstore.Lease, bool, error) {
	if err := req.Validate(); err != nil {
		return objstore.Lease{}, false, err
	}
	now := req.EffectiveTime()
	key := s.leaseKey(req.Name)
	current, modRevision, err := s.getLeaseWithRevision(ctx, key)
	if err != nil {
		return objstore.Lease{}, false, err
	}
	if current.Holder != req.Holder || current.Token != req.Token {
		return current, false, nil
	}
	ka, err := s.client.KeepAliveOnce(ctx, clientv3.LeaseID(req.Token))
	if isEtcdLeaseNotFound(err) {
		return current, false, nil
	}
	if err != nil {
		return objstore.Lease{}, false, err
	}
	if ka == nil || ka.TTL <= 0 {
		return current, false, nil
	}
	current.ExpiresAt = now.Add(time.Duration(ka.TTL) * time.Second)
	current.UpdatedAt = now
	current.Metadata = req.Metadata
	value, err := json.Marshal(storedLease(current))
	if err != nil {
		return objstore.Lease{}, false, err
	}
	txn, err := s.client.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(key), "=", modRevision)).
		Then(clientv3.OpPut(key, string(value), clientv3.WithLease(clientv3.LeaseID(req.Token)))).
		Commit()
	if isEtcdLeaseNotFound(err) {
		return current, false, nil
	}
	if err != nil {
		return objstore.Lease{}, false, err
	}
	if !txn.Succeeded {
		return objstore.Lease{}, false, objstore.ErrConflict
	}
	return current, true, nil
}

// ReleaseLease implements objstore.LeaseStore.
func (s *Store) ReleaseLease(ctx context.Context, req objstore.LeaseRequest) error {
	if err := req.ValidateIdentity(); err != nil {
		return err
	}
	key := s.leaseKey(req.Name)
	current, modRevision, err := s.getLeaseWithRevision(ctx, key)
	if err != nil {
		return err
	}
	if current.Holder != req.Holder || current.Token != req.Token {
		return objstore.ErrConflict
	}
	txn, err := s.client.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(key), "=", modRevision)).
		Then(
			clientv3.OpDelete(key),
			clientv3.OpDelete(s.leaseFenceKey(req.Name)),
		).
		Commit()
	if err != nil {
		return err
	}
	if !txn.Succeeded {
		return objstore.ErrConflict
	}
	_, _ = s.client.Revoke(ctx, clientv3.LeaseID(req.Token))
	return nil
}
