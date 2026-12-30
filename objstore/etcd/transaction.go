package etcd

import (
	"context"
	"fmt"
	"time"

	"github.com/fastabc/fastkit/objstore"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// Apply implements objstore.Store.
func (s *Store) Apply(ctx context.Context, changes []objstore.Change) (int64, error) {
	return s.applyChanges(ctx, changes, nil)
}

func (s fencedStore) Apply(ctx context.Context, changes []objstore.Change) (int64, error) {
	token, err := s.fenceToken(ctx)
	if err != nil {
		return 0, err
	}
	return s.applyChanges(ctx, changes, &token)
}

func (s *Store) applyChanges(ctx context.Context, changes []objstore.Change, token *objstore.FenceToken) (int64, error) {
	ctx, done := s.requestContext(ctx)
	defer done()
	if err := objstore.ValidateChanges(changes); err != nil {
		return 0, err
	}
	if limit := s.MaxTransactionChanges(); len(changes) > limit {
		return 0, fmt.Errorf("%w: %d changes, limit %d", objstore.ErrTransactionTooLarge, len(changes), limit)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var cmps []clientv3.Cmp
	if token != nil {
		cmps = append(cmps, s.fenceCompare(*token))
	}
	if len(changes) == 0 && token == nil {
		resp, err := s.client.Get(ctx, s.objectsRoot(), clientv3.WithPrefix(), clientv3.WithKeysOnly(), clientv3.WithLimit(1))
		if err != nil {
			return 0, err
		}
		return resp.Header.Revision, nil
	}
	ops := make([]clientv3.Op, 0, len(changes))
	now := time.Now().UTC()
	for _, ch := range changes {
		obj := ch.Object
		key := s.objectKey(obj.Key.Normalized())
		if !ch.Unconditional {
			cmps = append(cmps, clientv3.Compare(clientv3.ModRevision(key), "=", obj.Revision))
		}
		if ch.CheckOnly {
			continue
		}
		if ch.Delete {
			ops = append(ops, clientv3.OpDelete(key))
			continue
		}
		data, err := encodeStoredObject(now, obj.Labels, obj.Data)
		if err != nil {
			return 0, err
		}
		if obj.Lease > 0 {
			ops = append(ops, clientv3.OpPut(key, string(data), clientv3.WithLease(clientv3.LeaseID(obj.Lease))))
		} else {
			ops = append(ops, clientv3.OpPut(key, string(data)))
		}
	}
	txn := s.client.Txn(ctx)
	if len(cmps) > 0 {
		txn = txn.If(cmps...)
	}
	if len(ops) > 0 {
		txn = txn.Then(ops...)
	}
	result, err := txn.Commit()
	if isEtcdLeaseNotFound(err) {
		return 0, objstore.ErrLeaseNotFound
	}
	if err != nil {
		return 0, err
	}
	if !result.Succeeded {
		if token != nil {
			return 0, s.conflictError(ctx, *token)
		}
		return 0, objstore.ErrConflict
	}
	return result.Header.Revision, nil
}
