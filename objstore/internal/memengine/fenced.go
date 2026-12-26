package memengine

import (
	"context"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

// Fenced returns a backend-native leader-fenced Store view whose writes check
// the lease token atomically under Engine's write lock.
func (e *Engine) Fenced(source objstore.FenceTokenSource) objstore.Store {
	return fencedEngine{Engine: e, source: source}
}

type fencedEngine struct {
	*Engine
	source objstore.FenceTokenSource
}

var (
	_ objstore.Store         = fencedEngine{}
	_ objstore.MetaLister    = fencedEngine{}
	_ objstore.ResumeWatcher = fencedEngine{}
	_ objstore.Unwrapper     = fencedEngine{}
)

func (f fencedEngine) Unwrap() objstore.Store { return f.Engine }

func (e *Engine) checkFenceLocked(token objstore.FenceToken, now time.Time) error {
	if token.Name == "" || token.Holder == "" {
		return &objstore.FenceError{}
	}
	lease, ok := e.leases[token.Name]
	if !ok {
		return &objstore.FenceError{}
	}
	if token.Token <= 0 || lease.Holder != token.Holder || lease.Token != token.Token || !lease.ExpiresAt.After(now.UTC()) {
		return &objstore.FenceError{Metadata: lease.Metadata}
	}
	return nil
}

func (f fencedEngine) resolveToken(ctx context.Context) (objstore.FenceToken, error) {
	if f.source == nil {
		return objstore.FenceToken{}, &objstore.FenceError{}
	}
	return f.source(ctx), nil
}

func (f fencedEngine) Fenced(source objstore.FenceTokenSource) objstore.Store {
	return fencedEngine{Engine: f.Engine, source: source}
}

func (f fencedEngine) Put(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	token, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	return f.putObject(obj, false, 0, &token)
}

func (f fencedEngine) Create(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	token, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	return f.putObject(obj, true, 0, &token)
}

func (f fencedEngine) Delete(ctx context.Context, key objstore.Key) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	token, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.deleteObject(key, 0, &token)
}

func (f fencedEngine) DeleteIfRevision(ctx context.Context, key objstore.Key, rev int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if rev <= 0 {
		return objstore.ErrConflict
	}
	token, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.deleteObject(key, rev, &token)
}

func (f fencedEngine) DeleteBatch(ctx context.Context, keys []objstore.Key) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	token, err := f.resolveToken(ctx)
	if err != nil {
		return 0, err
	}
	return f.deleteBatch(keys, &token)
}

func (f fencedEngine) Apply(ctx context.Context, changes []objstore.Change) (int64, error) {
	token, err := f.resolveToken(ctx)
	if err != nil {
		return 0, err
	}
	return f.applyChanges(ctx, changes, &token)
}

func (f fencedEngine) GrantLease(ctx context.Context, ttl time.Duration) (objstore.LeaseID, error) {
	token, err := f.resolveToken(ctx)
	if err != nil {
		return 0, err
	}
	return f.grantLease(ctx, ttl, &token)
}

func (f fencedEngine) KeepAlive(ctx context.Context, id objstore.LeaseID) error {
	token, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.keepAlive(ctx, id, &token)
}

func (f fencedEngine) RevokeLease(ctx context.Context, id objstore.LeaseID) error {
	token, err := f.resolveToken(ctx)
	if err != nil {
		return err
	}
	return f.revokeLease(ctx, id, &token)
}

func (f fencedEngine) PutWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	token, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	return f.putObject(obj, false, lease, &token)
}

func (f fencedEngine) CreateWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	token, err := f.resolveToken(ctx)
	if err != nil {
		return objstore.Object{}, err
	}
	return f.putObject(obj, true, lease, &token)
}
