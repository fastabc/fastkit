package file

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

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
