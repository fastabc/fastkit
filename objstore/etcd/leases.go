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
	current, err := s.readLease(ctx, s.leaseKey(name))
	return current.Lease, err
}

// AcquireLease implements objstore.LeaseStore. Ownership expiry is strictly
// governed by etcd's server-side Raft lease TTL rather than client wall clocks.
func (s *Store) AcquireLease(ctx context.Context, req objstore.LeaseRequest) (objstore.Lease, bool, error) {
	if err := req.Validate(); err != nil {
		return objstore.Lease{}, false, err
	}
	now := req.EffectiveTime()
	key := s.leaseKey(req.Name)
	current, err := s.readLease(ctx, key)
	if err != nil && !errors.Is(err, objstore.ErrNotFound) {
		return objstore.Lease{}, false, err
	}
	if err == nil && current.Holder != req.Holder {
		return current.Lease, false, nil
	}

	grant, err := s.client.Grant(ctx, ttlSeconds(req.TTL))
	if err != nil {
		return objstore.Lease{}, false, err
	}
	// Native lease IDs are unique, but not ordered across cluster members.
	// Reserve an MVCC revision for this attempt. Comparing the reservation
	// at commit prevents an older, delayed acquisition from succeeding even if
	// an intervening holder acquired and released the same (now absent) key.
	// The marker belongs to the grant: release, expiry and failed attempts
	// leave no permanent counter or tombstone in the application's keyspace.
	reservationKey := s.prefix + "/lease-reservations/" + escape(req.Name)
	reserved, err := s.client.Put(ctx, reservationKey, "", clientv3.WithLease(grant.ID))
	if err != nil {
		_, _ = s.client.Revoke(ctx, grant.ID)
		return objstore.Lease{}, false, err
	}
	next := objstore.Lease{
		Name:      req.Name,
		Holder:    req.Holder,
		Metadata:  req.Metadata,
		Token:     reserved.Header.Revision,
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
	if current.revision != 0 {
		cmp = clientv3.Compare(clientv3.ModRevision(key), "=", current.revision)
	}
	txn, err := s.client.Txn(ctx).If(cmp, clientv3.Compare(clientv3.ModRevision(reservationKey), "=", next.Token)).Then(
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
	if current.nativeID != 0 && current.nativeID != grant.ID {
		_, _ = s.client.Revoke(ctx, current.nativeID)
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
	current, err := s.readLease(ctx, key)
	if err != nil {
		return objstore.Lease{}, false, err
	}
	if current.Holder != req.Holder || current.Token != req.Token {
		return current.Lease, false, nil
	}
	ka, err := s.client.KeepAliveOnce(ctx, current.nativeID)
	if isEtcdLeaseNotFound(err) {
		return current.Lease, false, nil
	}
	if err != nil {
		return objstore.Lease{}, false, err
	}
	if ka == nil || ka.TTL <= 0 {
		return current.Lease, false, nil
	}
	current.ExpiresAt = now.Add(time.Duration(ka.TTL) * time.Second)
	current.UpdatedAt = now
	current.Metadata = req.Metadata
	value, err := json.Marshal(storedLease(current.Lease))
	if err != nil {
		return objstore.Lease{}, false, err
	}
	txn, err := s.client.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(key), "=", current.revision)).
		Then(clientv3.OpPut(key, string(value), clientv3.WithLease(current.nativeID))).
		Commit()
	if isEtcdLeaseNotFound(err) {
		return current.Lease, false, nil
	}
	if err != nil {
		return objstore.Lease{}, false, err
	}
	if !txn.Succeeded {
		return objstore.Lease{}, false, objstore.ErrConflict
	}
	return current.Lease, true, nil
}

// ReleaseLease implements objstore.LeaseStore.
func (s *Store) ReleaseLease(ctx context.Context, req objstore.LeaseRequest) error {
	if err := req.ValidateIdentity(); err != nil {
		return err
	}
	key := s.leaseKey(req.Name)
	current, err := s.readLease(ctx, key)
	if err != nil {
		return err
	}
	if current.Holder != req.Holder || current.Token != req.Token {
		return objstore.ErrConflict
	}
	txn, err := s.client.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(key), "=", current.revision)).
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
	_, _ = s.client.Revoke(ctx, current.nativeID)
	return nil
}
