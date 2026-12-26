package file

import (
	"context"
	"time"

	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/internal/memengine"
)

type fencedFileStore struct {
	*Store
	fenced objstore.Store
	source objstore.FenceTokenSource
}

var (
	_ objstore.Store         = fencedFileStore{}
	_ objstore.MetaLister    = fencedFileStore{}
	_ objstore.ResumeWatcher = fencedFileStore{}
	_ objstore.Unwrapper     = fencedFileStore{}
)

func (f fencedFileStore) Unwrap() objstore.Store { return f.Store }

func (f fencedFileStore) resolveToken(ctx context.Context) (objstore.FenceToken, error) {
	if f.source == nil {
		return objstore.FenceToken{}, &objstore.FenceError{}
	}
	return f.source(ctx), nil
}

func (f fencedFileStore) Fenced(source objstore.FenceTokenSource) objstore.Store {
	return f.Store.Fenced(source)
}

func (f fencedFileStore) Put(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	res := f.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpPut, Object: obj, Fence: &tok})
	return res.Obj, res.Err
}

func (f fencedFileStore) Create(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	res := f.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpCreate, Object: obj, Fence: &tok})
	return res.Obj, res.Err
}

func (f fencedFileStore) Delete(ctx context.Context, key objstore.Key) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpDelete, Key: key, Fence: &tok}).Err
}

func (f fencedFileStore) DeleteIfRevision(ctx context.Context, key objstore.Key, rev int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if rev <= 0 {
		return objstore.ErrConflict
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpDelete, Key: key, Revision: rev, Fence: &tok}).Err
}

func (f fencedFileStore) DeleteBatch(ctx context.Context, keys []objstore.Key) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return 0, err
	}
	res := f.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpDeleteBatch, Keys: keys, Fence: &tok})
	return res.Count, res.Err
}

func (f fencedFileStore) Apply(ctx context.Context, changes []objstore.Change) (int64, error) {
	if err := objstore.ValidateChanges(changes); err != nil {
		return 0, err
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return 0, err
	}
	res := f.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpApply, Changes: changes, Fence: &tok})
	return res.Revision, res.Err
}

func (f fencedFileStore) GrantLease(ctx context.Context, ttl time.Duration) (objstore.LeaseID, error) {
	return f.fenced.GrantLease(ctx, ttl)
}

func (f fencedFileStore) KeepAlive(ctx context.Context, id objstore.LeaseID) error {
	return f.fenced.KeepAlive(ctx, id)
}

func (f fencedFileStore) RevokeLease(ctx context.Context, id objstore.LeaseID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id <= 0 {
		return objstore.ErrLeaseNotFound
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpRevokeLease, LeaseID: id, Fence: &tok}).Err
}

func (f fencedFileStore) PutWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	res := f.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpPut, Object: obj, LeaseID: lease, Fence: &tok})
	return res.Obj, res.Err
}

func (f fencedFileStore) CreateWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	tok, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	res := f.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpCreate, Object: obj, LeaseID: lease, Fence: &tok})
	return res.Obj, res.Err
}
