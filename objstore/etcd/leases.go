package etcd

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/fastabc/fastkit/objstore"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// GetLease observes the named term and derives its timing from native TTL,
// rather than treating the persisted metadata's timestamp as current. The
// estimate is deliberately conservative: sample before the TTL RPC and use
// whole seconds without rounding up. Re-read the lease key linearly to
// ensure the observed TTL still belongs to the same current term.
func (s *Store) GetLease(ctx context.Context, name string) (objstore.Lease, error) {
	ctx, done := s.requestContext(ctx)
	defer done()
	if name == "" {
		return objstore.Lease{}, objstore.ErrInvalidLeaseRequest
	}
	key := s.leaseKey(name)
	current, err := s.readLease(ctx, key)
	if err != nil {
		return objstore.Lease{}, err
	}
	return s.observeLease(ctx, key, current)
}

// observeLease shares the same native TTL observation for inspection and
// denied acquire/renew attempts. A durable metadata timestamp is insufficient
// after lease-only renewal. Retry a changed term, not an uncertain TTL RPC.
func (s *Store) observeLease(ctx context.Context, key string, current observedLease) (objstore.Lease, error) {
	for range 3 {
		observedAt := time.Now().UTC()
		ttl, err := s.client.TimeToLive(ctx, current.nativeID)
		missing := isEtcdLeaseNotFound(err) || err == nil && (ttl == nil || ttl.TTL < 0)
		if err != nil && !missing {
			return objstore.Lease{}, err
		}
		same, err := s.sameLeaseRevision(ctx, key, current)
		if err != nil {
			return objstore.Lease{}, err
		}
		if !same {
			current, err = s.readLease(ctx, key)
			if err != nil {
				return objstore.Lease{}, err
			}
			continue
		}
		if missing {
			return objstore.Lease{}, objstore.ErrNotFound
		}
		maxSecs := int64(math.MaxInt64 / int64(time.Second))
		if ttl.TTL > maxSecs || ttl.GrantedTTL <= 0 || ttl.GrantedTTL > maxSecs {
			return objstore.Lease{}, objstore.ErrInvalidLeaseTTL
		}
		current.ExpiresAt = observedAt.Add(time.Duration(ttl.TTL) * time.Second)
		current.UpdatedAt = current.ExpiresAt.Add(-time.Duration(ttl.GrantedTTL) * time.Second)
		if current.UpdatedAt.After(observedAt) {
			// Native failover may extend a lease; never claim a future
			// update time while reporting the conservative TTL estimate.
			current.UpdatedAt = observedAt
		}
		return current.Lease, nil
	}
	return objstore.Lease{}, objstore.ErrConflict
}

// unacquiredLease returns only an observed current term. A disappearing
// lease means no leader hint for this attempt; callers may try again. Any
// unknown observation error is propagated rather than returning stale timing.
func (s *Store) unacquiredLease(ctx context.Context, key string, current observedLease) (objstore.Lease, bool, error) {
	lease, err := s.observeLease(ctx, key, current)
	if errors.Is(err, objstore.ErrNotFound) {
		return objstore.Lease{}, false, nil
	}
	return lease, false, err
}

// sameLeaseRevision confirms the pre-operation snapshot through a read-only
// linearizable lookup; no MVCC revision or lease attachment is modified.
func (s *Store) sameLeaseRevision(ctx context.Context, key string, current observedLease) (bool, error) {
	res, err := s.client.Get(ctx, key)
	if err != nil {
		return false, err
	}
	return len(res.Kvs) == 1 && res.Kvs[0].ModRevision == current.revision && clientv3.LeaseID(res.Kvs[0].Lease) == current.nativeID, nil
}

// AcquireLease implements objstore.LeaseStore. Ownership expiry is strictly
// governed by etcd's server-side Raft lease TTL rather than client wall clocks.
func (s *Store) AcquireLease(ctx context.Context, req objstore.LeaseRequest) (objstore.Lease, bool, error) {
	ctx, done := s.requestContext(ctx)
	defer done()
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
		return s.unacquiredLease(ctx, key, current)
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
	ctx, done := s.requestContext(ctx)
	defer done()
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
		return s.unacquiredLease(ctx, key, current)
	}
	ka, err := s.client.KeepAliveOnce(ctx, current.nativeID)
	if isEtcdLeaseNotFound(err) {
		return s.unacquiredLease(ctx, key, current)
	}
	if err != nil {
		return objstore.Lease{}, false, err
	}
	if ka == nil || ka.TTL <= 0 {
		return s.unacquiredLease(ctx, key, current)
	}
	if ka.TTL > int64(math.MaxInt64/int64(time.Second)) {
		return objstore.Lease{}, false, objstore.ErrInvalidLeaseTTL
	}
	next := current.Lease
	next.ExpiresAt = now.Add(time.Duration(ka.TTL) * time.Second)
	next.UpdatedAt = now
	if current.Metadata == req.Metadata {
		// The native lessor already refreshed expiry. A KV write just to
		// persist timestamps is redundant. Confirm the term after the
		// keepalive, since a concurrent release or acquisition may have
		// invalidated ownership during that RPC.
		same, err := s.sameLeaseRevision(ctx, key, current)
		if err != nil {
			return objstore.Lease{}, false, err
		}
		if !same {
			return objstore.Lease{}, false, objstore.ErrConflict
		}
		return next, true, nil
	}
	next.Metadata = req.Metadata
	value, err := json.Marshal(storedLease(next))
	if err != nil {
		return objstore.Lease{}, false, err
	}
	txn, err := s.client.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(key), "=", current.revision)).
		Then(clientv3.OpPut(key, string(value), clientv3.WithLease(current.nativeID))).
		Commit()
	if isEtcdLeaseNotFound(err) {
		return s.unacquiredLease(ctx, key, current)
	}
	if err != nil {
		return objstore.Lease{}, false, err
	}
	if !txn.Succeeded {
		return objstore.Lease{}, false, objstore.ErrConflict
	}
	return next, true, nil
}

// ReleaseLease implements objstore.LeaseStore.
func (s *Store) ReleaseLease(ctx context.Context, req objstore.LeaseRequest) error {
	ctx, done := s.requestContext(ctx)
	defer done()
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
