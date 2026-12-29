package file_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/file"
)

func TestFileConcurrentPipelineLinearizabilityAndReads(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "pipeline")
	s, err := file.Open(dir, file.Options{CompactOps: 16})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Concurrent CAS race on the exact same key: strictly one winner.
	casKey := objstore.Key{Scope: "s", Kind: "cas", Name: "singleton"}
	initial, err := s.Create(ctx, objstore.Object{Key: casKey, Data: []byte("v0")})
	if err != nil {
		t.Fatal(err)
	}
	const contenders = 16
	var winners, conflicts atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range contenders {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			_, err := s.Put(ctx, objstore.Object{
				Key:      casKey,
				Revision: initial.Revision,
				Data:     []byte(fmt.Sprintf("winner-%d", id)),
			})
			switch {
			case err == nil:
				winners.Add(1)
			case errors.Is(err, objstore.ErrConflict):
				conflicts.Add(1)
			default:
				t.Errorf("unexpected CAS err: %v", err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if winners.Load() != 1 || conflicts.Load() != contenders-1 {
		t.Fatalf("CAS winners=%d conflicts=%d, want 1/%d", winners.Load(), conflicts.Load(), contenders-1)
	}

	// 2. Concurrent distinct writes + concurrent reads + background compaction.
	const workers = 12
	const perWorker = 8
	readStop := make(chan struct{})
	var readWG sync.WaitGroup
	for range 4 {
		readWG.Add(1)
		go func() {
			defer readWG.Done()
			for {
				select {
				case <-readStop:
					return
				default:
					if _, err := s.List(ctx, objstore.Range{Scope: "s", Kind: "item"}); err != nil {
						t.Errorf("concurrent List: %v", err)
						return
					}
				}
			}
		}()
	}
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := range perWorker {
				k := objstore.Key{Scope: "s", Kind: "item", Name: fmt.Sprintf("w%02d-k%02d", worker, j)}
				if _, err := s.Create(ctx, objstore.Object{Key: k, Data: []byte("ok")}); err != nil {
					t.Errorf("Create %v: %v", k, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(readStop)
	readWG.Wait()

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := file.Open(dir, file.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s2.Close() }()
	items, err := s2.List(ctx, objstore.Range{Scope: "s", Kind: "item"})
	if err != nil || len(items) != workers*perWorker {
		t.Fatalf("reopened items = (%d, %v), want %d", len(items), err, workers*perWorker)
	}
}

func TestKeepAliveDoesNotWaitBehindUnrelatedSync(t *testing.T) {
	ctx := t.Context()
	var block atomic.Bool
	syncEntered, allowSync := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(allowSync) }) }
	s, err := file.Open(filepath.Join(t.TempDir(), "keepalive"), file.Options{
		CompactOps: 10000,
		SyncFile: func(f *os.File) error {
			if block.CompareAndSwap(true, false) {
				close(syncEntered)
				<-allowSync
			}
			return f.Sync()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	defer release()
	l, ok, err := s.AcquireLease(ctx, objstore.LeaseRequest{Name: "coordinator", Holder: "holder", TTL: time.Minute})
	if err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	live := s.Fenced(objstore.StaticFence(l.Name, l.Holder, l.Token))
	stale := s.Fenced(objstore.StaticFence(l.Name, l.Holder, l.Token+1))
	id, err := live.GrantLease(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	block.Store(true)
	writeDone := make(chan error, 1)
	go func() {
		_, err := s.Put(ctx, objstore.Object{Key: objstore.Key{Scope: "local", Kind: "sample", Name: "write"}})
		writeDone <- err
	}()
	select {
	case <-syncEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("did not suspend WAL sync")
	}
	for _, step := range []struct {
		backend objstore.Store
		want    error
	}{
		{s, nil}, {live, nil}, {stale, objstore.ErrFenceRejected},
	} {
		done := make(chan error, 1)
		go func() { done <- step.backend.KeepAlive(ctx, id) }()
		select {
		case err := <-done:
			if !errors.Is(err, step.want) {
				t.Errorf("keepalive: %v, want %v", err, step.want)
			}
		case <-time.After(350 * time.Millisecond):
			// Release the suspended writer before failing so cleanup cannot deadlock.
			release()
			<-done
			<-writeDone
			t.Fatal("ephemeral keepalive blocked on unrelated durable write")
		}
	}
	release()
	if err := <-writeDone; err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeLease(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := s.KeepAlive(ctx, id); !errors.Is(err, objstore.ErrLeaseNotFound) {
		t.Fatalf("revoked lease renewed: %v", err)
	}
}

func TestFileAtomicLeaseApplyRollsBackOnSyncFailure(t *testing.T) {
	ctx := t.Context()
	var fail atomic.Bool
	s, err := file.Open(filepath.Join(t.TempDir(), "rollback"), file.Options{SyncFile: func(f *os.File) error {
		if fail.CompareAndSwap(true, false) {
			return errors.New("injected write sync failure")
		}
		return f.Sync()
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	one, err := s.GrantLease(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	two, err := s.GrantLease(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	a := objstore.Object{Key: objstore.Key{Scope: "rollback", Kind: "leased", Name: "a"}, Lease: one}
	b := objstore.Object{Key: objstore.Key{Scope: "rollback", Kind: "leased", Name: "b"}, Lease: two}
	changes := []objstore.Change{{Object: a}, {Object: b}}
	fail.Store(true)
	if _, err := s.Apply(ctx, changes); err == nil || errors.Is(err, objstore.ErrCommitUncertain) {
		t.Fatalf("expected confirmed rollback: %v", err)
	}
	for _, o := range []objstore.Object{a, b} {
		if _, err := s.Get(ctx, o.Key); !errors.Is(err, objstore.ErrNotFound) {
			t.Fatalf("uncommitted object %s: %v", o.Key.Name, err)
		}
	}
	s.Lock()
	snap := s.SnapshotLocked()
	s.Unlock()
	if len(snap.ObjectLeases) != 0 {
		t.Fatalf("uncommitted persisted leases: %+v", snap.ObjectLeases)
	}
	if _, err := s.Apply(ctx, changes); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeLease(ctx, one); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, a.Key); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("binding after retry: %v", err)
	}
	if _, err := s.Get(ctx, b.Key); err != nil {
		t.Fatal(err)
	}
}
