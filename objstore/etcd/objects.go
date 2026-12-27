package etcd

import (
	"context"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"

	"github.com/fastabc/fastkit/objstore"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// Get implements objstore.Store.
func (s *Store) Get(ctx context.Context, key objstore.Key) (objstore.Object, error) {
	if err := key.Validate(); err != nil {
		return objstore.Object{}, err
	}
	key = key.Normalized()
	resp, err := s.client.Get(ctx, s.objectKey(key))
	if err != nil {
		return objstore.Object{}, err
	}
	if len(resp.Kvs) == 0 {
		return objstore.Object{}, objstore.ErrNotFound
	}
	return s.decodeObjectKV(resp.Kvs[0])
}

// rangeOptions deliberately does not push Limit into etcd: escaped key byte
// order differs from the public decoded (Scope, Kind, Name) order. Applying
// a backend limit before filtering and ordering could return the wrong objects.
func rangeOptions(keysOnly bool) []clientv3.OpOption {
	opts := []clientv3.OpOption{clientv3.WithPrefix()}
	if keysOnly {
		opts = append(opts, clientv3.WithKeysOnly())
	}
	return opts
}

func (s *Store) decodeRangeKV(kv *mvccpb.KeyValue, keysOnly bool) (objstore.Object, error) {
	if !keysOnly {
		return s.decodeObjectKV(kv)
	}
	key, err := s.parseObjectKey(string(kv.Key))
	if err != nil {
		return objstore.Object{}, err
	}
	return objstore.Object{Key: key, Revision: kv.ModRevision}, nil
}

// List implements objstore.Store, pushing selectors and key-only projection
// into etcd when possible, and enforcing the portable decoded-key ordering.
func (s *Store) List(ctx context.Context, r objstore.Range) ([]objstore.Object, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	resp, err := s.client.Get(ctx, s.objectListPrefix(r), rangeOptions(r.KeysOnly)...)
	if err != nil {
		return nil, err
	}
	out := make([]objstore.Object, 0, len(resp.Kvs))
	for _, kv := range resp.Kvs {
		obj, err := s.decodeRangeKV(kv, r.KeysOnly)
		if err != nil {
			return nil, err
		}
		if r.Matches(obj.Key) {
			out = append(out, obj)
		}
	}
	objstore.SortObjects(out)
	if r.Limit > 0 && len(out) > r.Limit {
		out = out[:r.Limit:r.Limit]
	}
	return out, nil
}

// ListMeta implements objstore.MetaLister without allocating/copying Data.
func (s *Store) ListMeta(ctx context.Context, r objstore.Range) ([]objstore.ObjectMeta, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	resp, err := s.client.Get(ctx, s.objectListPrefix(r), rangeOptions(r.KeysOnly)...)
	if err != nil {
		return nil, err
	}
	out := make([]objstore.ObjectMeta, 0, len(resp.Kvs))
	for _, kv := range resp.Kvs {
		var meta objstore.ObjectMeta
		if r.KeysOnly {
			obj, err := s.decodeRangeKV(kv, true)
			if err != nil {
				return nil, err
			}
			meta = objstore.ObjectMeta{Key: obj.Key, Revision: obj.Revision}
		} else {
			meta, err = s.decodeObjectMetaKV(kv)
			if err != nil {
				return nil, err
			}
		}
		if r.Matches(meta.Key) {
			out = append(out, meta)
		}
	}
	objstore.SortObjectMeta(out)
	if r.Limit > 0 && len(out) > r.Limit {
		out = out[:r.Limit:r.Limit]
	}
	return out, nil
}

func (s *Store) putObjectCore(
	ctx context.Context,
	obj objstore.Object,
	createOnly bool,
	lease objstore.LeaseID,
	token *objstore.FenceToken,
	conflictErr func(context.Context, objstore.FenceToken) error,
) (objstore.Object, error) {
	if err := obj.Key.Validate(); err != nil {
		return objstore.Object{}, err
	}
	if lease < 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	if (createOnly && obj.Revision != 0) || obj.Revision < 0 {
		return objstore.Object{}, objstore.ErrConflict
	}
	obj.Key = obj.Key.Normalized()
	obj.UpdatedAt = time.Now().UTC()
	value, err := encodeStoredObject(obj.UpdatedAt, obj.Labels, obj.Data)
	if err != nil {
		return objstore.Object{}, err
	}
	key := s.objectKey(obj.Key)
	var opOpts []clientv3.OpOption
	if lease > 0 {
		opOpts = append(opOpts, clientv3.WithLease(clientv3.LeaseID(lease)))
	}
	var cmps []clientv3.Cmp
	if token != nil {
		cmps = append(cmps, s.fenceCompare(*token))
	}
	if createOnly {
		cmps = append(cmps, clientv3.Compare(clientv3.CreateRevision(key), "=", 0))
	} else if obj.Revision != 0 {
		cmps = append(cmps, clientv3.Compare(clientv3.ModRevision(key), "=", obj.Revision))
	}
	mapErr := func(err error) error {
		if lease > 0 && isEtcdLeaseNotFound(err) {
			return objstore.ErrLeaseNotFound
		}
		return err
	}
	var revision int64
	if len(cmps) == 0 {
		resp, err := s.client.Put(ctx, key, string(value), opOpts...)
		if err != nil {
			return objstore.Object{}, mapErr(err)
		}
		revision = resp.Header.Revision
	} else {
		txn, err := s.client.Txn(ctx).If(cmps...).Then(clientv3.OpPut(key, string(value), opOpts...)).Commit()
		if err != nil {
			return objstore.Object{}, mapErr(err)
		}
		if !txn.Succeeded {
			if token != nil && conflictErr != nil {
				return objstore.Object{}, conflictErr(ctx, *token)
			}
			return objstore.Object{}, objstore.ErrConflict
		}
		revision = txn.Header.Revision
	}
	obj.Revision = revision
	obj.Lease = lease
	return obj.Clone(), nil
}

// Put implements objstore.Store.
func (s *Store) Put(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	return s.putObjectCore(ctx, obj, false, 0, nil, nil)
}

// Create implements objstore.Store.
func (s *Store) Create(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	return s.putObjectCore(ctx, obj, true, 0, nil, nil)
}

func (s fencedStore) putFenced(ctx context.Context, obj objstore.Object, createOnly bool, lease objstore.LeaseID) (objstore.Object, error) {
	token, err := s.fenceToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	return s.putObjectCore(ctx, obj, createOnly, lease, &token, s.conflictError)
}

func (s fencedStore) Put(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	return s.putFenced(ctx, obj, false, 0)
}

func (s fencedStore) Create(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	return s.putFenced(ctx, obj, true, 0)
}

func (s *Store) deleteObjectCore(ctx context.Context, key objstore.Key, token *objstore.FenceToken) error {
	if err := key.Validate(); err != nil {
		return err
	}
	ek := s.objectKey(key.Normalized())
	if token == nil {
		resp, err := s.client.Delete(ctx, ek)
		if err != nil {
			return err
		}
		if resp.Deleted == 0 {
			return objstore.ErrNotFound
		}
		return nil
	}
	txn, err := s.client.Txn(ctx).
		If(s.fenceCompare(*token)).
		Then(clientv3.OpDelete(ek)).
		Commit()
	if err != nil {
		return err
	}
	if !txn.Succeeded {
		return s.conflictError(ctx, *token)
	}
	if len(txn.Responses) == 0 || txn.Responses[0].GetResponseDeleteRange().GetDeleted() == 0 {
		return objstore.ErrNotFound
	}
	return nil
}

func (s *Store) deleteBatchCore(ctx context.Context, keys []objstore.Key, token *objstore.FenceToken) (int, error) {
	for _, key := range keys {
		if err := key.Validate(); err != nil {
			return 0, err
		}
	}
	if len(keys) == 0 {
		if token != nil {
			txn, err := s.client.Txn(ctx).If(s.fenceCompare(*token)).Commit()
			if err != nil {
				return 0, err
			}
			if !txn.Succeeded {
				return 0, s.conflictError(ctx, *token)
			}
		}
		return 0, nil
	}
	dedup := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		ek := s.objectKey(key.Normalized())
		if _, dup := seen[ek]; dup {
			continue
		}
		seen[ek] = struct{}{}
		dedup = append(dedup, ek)
	}
	batch := s.deleteBatchSize()
	var fence clientv3.Cmp
	if token != nil {
		batch = s.MaxTransactionChanges()
		fence = s.fenceCompare(*token)
	}
	removed := 0
	for start := 0; start < len(dedup); start += batch {
		end := min(start+batch, len(dedup))
		ops := make([]clientv3.Op, 0, end-start)
		for _, ek := range dedup[start:end] {
			ops = append(ops, clientv3.OpDelete(ek))
		}
		tx := s.client.Txn(ctx)
		if token != nil {
			tx = tx.If(fence)
		}
		txn, err := tx.Then(ops...).Commit()
		if err != nil {
			return removed, err
		}
		if token != nil && !txn.Succeeded {
			return removed, s.conflictError(ctx, *token)
		}
		for _, resp := range txn.Responses {
			removed += int(resp.GetResponseDeleteRange().GetDeleted())
		}
	}
	return removed, nil
}

func (s *Store) deleteIfRevisionCore(ctx context.Context, key objstore.Key, rev int64, token *objstore.FenceToken) error {
	if err := key.Validate(); err != nil {
		return err
	}
	if rev <= 0 {
		return objstore.ErrConflict
	}
	ek := s.objectKey(key.Normalized())
	cmps := make([]clientv3.Cmp, 0, 2)
	if token != nil {
		cmps = append(cmps, s.fenceCompare(*token))
	}
	cmps = append(cmps, clientv3.Compare(clientv3.ModRevision(ek), "=", rev))
	txn, err := s.client.Txn(ctx).
		If(cmps...).
		Then(clientv3.OpDelete(ek)).
		Else(clientv3.OpGet(ek)).
		Commit()
	if err != nil {
		return err
	}
	if !txn.Succeeded {
		if token != nil {
			if err := s.conflictError(ctx, *token); objstore.IsFenceRejected(err) {
				return err
			}
		}
		if len(txn.Responses) > 0 && len(txn.Responses[0].GetResponseRange().GetKvs()) == 0 {
			return objstore.ErrNotFound
		}
		return objstore.ErrConflict
	}
	if len(txn.Responses) == 0 || txn.Responses[0].GetResponseDeleteRange().GetDeleted() == 0 {
		return objstore.ErrNotFound
	}
	return nil
}

// Delete implements objstore.Store.
func (s *Store) Delete(ctx context.Context, key objstore.Key) error {
	return s.deleteObjectCore(ctx, key, nil)
}

// DeleteBatch implements objstore.Store.
func (s *Store) DeleteBatch(ctx context.Context, keys []objstore.Key) (int, error) {
	return s.deleteBatchCore(ctx, keys, nil)
}

// DeleteIfRevision implements objstore.Store.
func (s *Store) DeleteIfRevision(ctx context.Context, key objstore.Key, rev int64) error {
	return s.deleteIfRevisionCore(ctx, key, rev, nil)
}

func (s fencedStore) Delete(ctx context.Context, key objstore.Key) error {
	token, err := s.fenceToken(ctx)
	if err != nil {
		return err
	}
	return s.deleteObjectCore(ctx, key, &token)
}

func (s fencedStore) DeleteBatch(ctx context.Context, keys []objstore.Key) (int, error) {
	token, err := s.fenceToken(ctx)
	if err != nil {
		return 0, err
	}
	return s.deleteBatchCore(ctx, keys, &token)
}

func (s fencedStore) DeleteIfRevision(ctx context.Context, key objstore.Key, rev int64) error {
	if rev <= 0 {
		return objstore.ErrConflict
	}
	token, err := s.fenceToken(ctx)
	if err != nil {
		return err
	}
	return s.deleteIfRevisionCore(ctx, key, rev, &token)
}
