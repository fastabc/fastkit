package file

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/internal/memengine"
)

func TestDependentBatchRollback(t *testing.T) {
	var fail atomic.Bool
	injected := errors.New("sync failure")
	st, err := Open(filepath.Join(t.TempDir(), "db"), Options{SyncFile: func(f *os.File) error {
		if fail.Swap(false) {
			return injected
		}
		return f.Sync()
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ch, err := st.Watch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	obj := objstore.Object{Key: objstore.Key{Kind: "cfg", Name: "one"}}
	req := func() *writeReq {
		return &writeReq{op: memengine.BatchOp{Kind: memengine.OpCreate, Object: obj}, done: make(chan memengine.BatchResult, 1)}
	}
	first, second := req(), req()
	fail.Store(true)
	retry := st.pipeline.executeBatch([]*writeReq{first, second})
	if len(retry) != 1 || retry[0] != second || len(second.done) != 0 || len(first.done) != 1 || !errors.Is((<-first.done).Err, injected) {
		t.Fatal("dependent create must be reevaluated after rollback")
	}
	if len(ch) != 0 {
		t.Fatal("failed write escaped")
	}
	if _, err := st.Get(t.Context(), obj.Key); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatal(err)
	}
	if len(st.pipeline.executeBatch(retry)) != 0 || len(second.done) != 1 {
		t.Fatal("retry incomplete")
	}
	if res := <-second.done; res.Err != nil || res.Obj.Revision != 1 || len(ch) != 1 || (<-ch).Revision != 1 {
		t.Fatal(res)
	}
}

func TestUnconfirmedRollbackRequiresReopen(t *testing.T) {
	for _, writer := range []string{"batch-put", "lease-reservation"} {
		t.Run(writer, func(t *testing.T) {
			dir, ctx := filepath.Join(t.TempDir(), "db"), t.Context()
			var unavailable atomic.Bool
			injected := errors.New("storage device sync failed")
			st, err := Open(dir, Options{SyncFile: func(f *os.File) error {
				if unavailable.Load() {
					return injected
				}
				return f.Sync()
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			key := objstore.Key{Kind: "cfg", Name: "k"}
			if _, err = st.Put(ctx, objstore.Object{Key: key, Data: []byte("before")}); err != nil {
				t.Fatal(err)
			}
			watch, err := st.Watch(ctx)
			if err != nil {
				t.Fatal(err)
			}
			unavailable.Store(true)
			if writer == "batch-put" {
				_, err = st.Put(ctx, objstore.Object{Key: key, Data: []byte("after")})
			} else {
				_, err = st.GrantLease(ctx, time.Minute)
			}
			if !errors.Is(err, objstore.ErrCommitUncertain) || !errors.Is(err, injected) {
				t.Fatalf("unconfirmed rollback = %v", err)
			}
			select {
			case _, ok := <-watch:
				if ok {
					t.Fatal("uncertain mutation was broadcast")
				}
			case <-time.After(time.Second):
				t.Fatal("uncertain watch kept alive")
			}
			unavailable.Store(false)
			if _, err = st.Get(ctx, key); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("read returned %v, want reopen required", err)
			}
			if _, err = st.Put(ctx, objstore.Object{Key: key}); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("write returned %v", err)
			}
			if err = st.Compact(); err == nil {
				t.Fatal("checkpoint after unconfirmed rollback")
			}
			if err = st.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(dir, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reopened.Close() }()
			if obj, err := reopened.Get(ctx, key); err != nil || string(obj.Data) != "before" {
				t.Fatalf("post-recovery %q, %v", obj.Data, err)
			}
			if _, err := reopened.Put(ctx, objstore.Object{Key: key}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
