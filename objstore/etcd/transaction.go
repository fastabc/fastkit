package etcd

import (
	"context"
	"encoding/json"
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
	return s.Store.applyChanges(ctx, changes, &token)
}

func (s *Store) applyChanges(ctx context.Context, changes []objstore.Change, token *objstore.FenceToken) (int64, error) {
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
		if token.Name == "" || token.Holder == "" || token.Token <= 0 {
			if token.Name != "" {
				if lease, err := s.GetLease(ctx, token.Name); err == nil {
					return 0, &objstore.FenceError{Metadata: lease.Metadata}
				}
			}
			return 0, &objstore.FenceError{}
		}
		cmps = append(cmps, s.fenceCompare(*token))
	}
	if len(changes) == 0 && token == nil {
		return 0, nil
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
		data, err := json.Marshal(storedObject{UpdatedAt: now, Labels: obj.Labels, Data: obj.Data})
		if err != nil {
			return 0, err
		}
		ops = append(ops, clientv3.OpPut(key, string(data)))
	}
	txn := s.client.Txn(ctx)
	if len(cmps) > 0 {
		txn = txn.If(cmps...)
	}
	if len(ops) > 0 {
		txn = txn.Then(ops...)
	}
	result, err := txn.Commit()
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
