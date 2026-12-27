package file_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastabc/fastkit/fsx"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/conformance"
	"github.com/fastabc/fastkit/objstore/file"
	"github.com/fastabc/fastkit/wal"
)

func TestFileConformance(t *testing.T) {
	conformance.RunBackend(t, func(t *testing.T) conformance.Backend {
		dir := filepath.Join(t.TempDir(), "store")
		s, err := file.Open(dir, file.Options{CompactOps: 32})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}, conformance.Options{})
}

func TestFilePersistenceCompactionLockingAndFaults(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "state")

	var failFile, failDir atomic.Bool
	s, err := file.Open(dir, file.Options{
		CompactOps: 4,
		SyncFile: func(f *os.File) error {
			if failFile.Load() {
				return errors.New("injected sync file failure")
			}
			return f.Sync()
		},
		SyncDir: func(d string) error {
			if failDir.Load() {
				return errors.New("injected sync dir failure")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Second open on same dir is rejected by exclusive lock.
	if _, err := file.Open(dir, file.Options{}); !errors.Is(err, fsx.ErrLocked) {
		t.Fatalf("second Open = %v, want fsx.ErrLocked", err)
	}

	// Write enough mutations to exercise both WAL append and automatic compaction.
	for i := range 7 {
		k := objstore.Key{Scope: "acme", Kind: "route", Name: fmt.Sprintf("r-%02d", i)}
		if _, err := s.Create(ctx, objstore.Object{Key: k, Data: []byte(fmt.Sprintf("v-%d", i))}); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
	}

	// SyncFile failure rolls back in-memory mutation cleanly.
	failFile.Store(true)
	if _, err := s.Create(ctx, objstore.Object{
		Key:  objstore.Key{Scope: "acme", Kind: "route", Name: "rolled-back"},
		Data: []byte("no"),
	}); err == nil {
		t.Fatal("expected sync failure")
	}
	failFile.Store(false)
	if _, err := s.Get(ctx, objstore.Key{Scope: "acme", Kind: "route", Name: "rolled-back"}); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("rolled-back key remained visible: %v", err)
	}

	// Compact + Close + Reopen preserves every committed object.
	if err := s.Compact(); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2, err := file.Open(dir, file.Options{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	objs, err := s2.List(ctx, objstore.Range{Scope: "acme", Kind: "route"})
	if err != nil || len(objs) != 7 {
		t.Fatalf("reopened list = (%d, %v), want 7", len(objs), err)
	}
	_ = s2.Close()

	// Empty (0-byte) snapshot.fks fails closed on reopen.
	if err := os.WriteFile(filepath.Join(dir, "snapshot.fks"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Open(dir, file.Options{}); !errors.Is(err, file.ErrCorruptSnapshot) {
		t.Fatalf("empty snapshot Open = %v, want ErrCorruptSnapshot", err)
	}
}

func TestFileRecoversUncompactedWALAfterAbruptExit(t *testing.T) {
	const envKey = "FASTKIT_OBJSTORE_FILE_CRASH_DIR"
	if dir := os.Getenv(envKey); dir != "" {
		s, err := file.Open(dir, file.Options{CompactOps: 1000})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 5 {
			k := objstore.Key{Scope: "prod", Kind: "bundle", Name: fmt.Sprintf("cert-%d", i)}
			if _, err := s.Create(context.Background(), objstore.Object{Key: k, Data: []byte("encrypted-blob")}); err != nil {
				t.Fatal(err)
			}
		}
		// Exit abruptly without Close() or Compact() so records exist only in WAL.
		os.Exit(44)
	}

	dir := filepath.Join(t.TempDir(), "crash-store")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFileRecoversUncompactedWALAfterAbruptExit$")
	cmd.Env = append(os.Environ(), envKey+"="+dir)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 44 {
		t.Fatalf("child exit unexpected: %v %s", err, out)
	}

	s, err := file.Open(dir, file.Options{})
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	defer func() { _ = s.Close() }()
	objs, err := s.List(t.Context(), objstore.Range{Scope: "prod", Kind: "bundle"})
	if err != nil || len(objs) != 5 {
		t.Fatalf("recovered objects = (%d, %v), want 5", len(objs), err)
	}
}

func BenchmarkFilePutAtScale(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("objects=%d", n), func(b *testing.B) {
			s, err := file.Open(filepath.Join(b.TempDir(), "state"), file.Options{CompactOps: 10000})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = s.Close() })
			ctx := context.Background()
			// Seed in one atomic Apply to keep setup fast.
			changes := make([]objstore.Change, n)
			for i := range n {
				changes[i] = objstore.Change{Object: objstore.Object{
					Key:  objstore.Key{Scope: "default", Kind: "Route", Name: fmt.Sprintf("r-%04d", i)},
					Data: []byte(`{"host":"a.example","path":"/"}`),
				}}
			}
			if _, err := s.Apply(ctx, changes); err != nil {
				b.Fatal(err)
			}
			if err := s.Compact(); err != nil {
				b.Fatal(err)
			}
			hot := objstore.Object{
				Key:  objstore.Key{Scope: "default", Kind: "Route", Name: "hot"},
				Data: []byte(`{"host":"b.example","path":"/"}`),
			}
			b.ResetTimer()
			for b.Loop() {
				if _, err := s.Put(ctx, hot); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestFileWatchFromAcrossRestartClosesStaleRevision(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "watchfrom-restart")
	s1, err := file.Open(dir, file.Options{})
	if err != nil {
		t.Fatal(err)
	}
	o1, err := s1.Create(ctx, objstore.Object{Key: objstore.Key{Kind: "cfg", Name: "a"}, Data: []byte("1")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s1.Create(ctx, objstore.Object{Key: objstore.Key{Kind: "cfg", Name: "b"}, Data: []byte("2")}); err != nil {
		t.Fatal(err)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := file.Open(dir, file.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s2.Close() }()

	// Stale pre-restart revision must close immediately to force a View resync.
	staleCh, err := s2.WatchFrom(ctx, o1.Revision, objstore.Range{Kind: "cfg"})
	if err != nil {
		t.Fatalf("WatchFrom stale: %v", err)
	}
	if _, ok := <-staleCh; ok {
		t.Fatal("expected closed channel for pre-restart revision")
	}

	// Current View revision resumes cleanly without gap.
	v, err := s2.View(ctx, []objstore.Range{{Kind: "cfg"}})
	if err != nil {
		t.Fatal(err)
	}
	o3, err := s2.Create(ctx, objstore.Object{Key: objstore.Key{Kind: "cfg", Name: "c"}, Data: []byte("3")})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := s2.WatchFrom(ctx, v.Revision, objstore.Range{Kind: "cfg"})
	if err != nil {
		t.Fatalf("WatchFrom current: %v", err)
	}
	batch, ok := <-ch
	if !ok || batch.Revision != o3.Revision || len(batch.Events) != 1 || batch.Events[0].Object.Key.Name != "c" {
		t.Fatalf("unexpected WatchFrom batch after restart: ok=%v batch=%+v", ok, batch)
	}
}

func TestFileCompactAfterCloseAndOversizedSnapshot(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "close-compact")
	s, err := file.Open(dir, file.Options{CompactOps: 100})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, objstore.Object{Key: objstore.Key{Kind: "k", Name: "a"}, Data: []byte("hello")}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Compact after Close = %v, want os.ErrClosed", err)
	}

	// Reopening with a tiny MaxSnapshotBytes must fail closed on oversized snapshot.
	if _, err := file.Open(dir, file.Options{MaxSnapshotBytes: 8}); !errors.Is(err, file.ErrCorruptSnapshot) {
		t.Fatalf("oversized snapshot Open = %v, want ErrCorruptSnapshot", err)
	}
	// Reopening normally recovers the preserved snapshot cleanly.
	s2, err := file.Open(dir, file.Options{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s2.Close() }()
	got, err := s2.Get(ctx, objstore.Key{Kind: "k", Name: "a"})
	if err != nil || string(got.Data) != "hello" {
		t.Fatalf("Get after reopen = (%+v, %v)", got, err)
	}
}

func TestFileRejectsNonBinaryMagicFailClosed(t *testing.T) {
	ctx := t.Context()

	// Non-FKS1 snapshot file fails closed with ErrCorruptSnapshot.
	snapDir := filepath.Join(t.TempDir(), "bad-snap")
	if err := os.MkdirAll(snapDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacySnap := `{"version":2,"logSeq":2,"objects":[{"Key":{"Scope":"default","Kind":"cfg","Name":"from-snap"},"Data":"c25hcA==","Revision":2}]}`
	if err := os.WriteFile(filepath.Join(snapDir, "snapshot.fks"), []byte(legacySnap), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Open(snapDir, file.Options{}); !errors.Is(err, file.ErrCorruptSnapshot) {
		t.Fatalf("non-FKS1 snapshot Open = %v, want ErrCorruptSnapshot", err)
	}

	// Non-FKM1 WAL payload fails closed with wal.ErrCorrupt.
	walDir := filepath.Join(t.TempDir(), "bad-wal")
	if err := os.MkdirAll(walDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wlog, err := wal.Open(filepath.Join(walDir, "wal"), wal.Options{NextSeq: 1})
	if err != nil {
		t.Fatal(err)
	}
	legacyMut := `{"v":1,"seq":1,"put":[{"Key":{"Scope":"default","Kind":"cfg","Name":"from-wal"},"Data":"d2Fs","Revision":1}]}`
	if _, err := wlog.Append(ctx, []byte(legacyMut), 1, 1); err != nil {
		t.Fatal(err)
	}
	if err := wlog.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Open(walDir, file.Options{}); !errors.Is(err, wal.ErrCorrupt) {
		t.Fatalf("non-FKM1 WAL Open = %v, want wal.ErrCorrupt", err)
	}

	// Normal open + compact produces FKS1 binary snapshot.fks.
	goodDir := filepath.Join(t.TempDir(), "good-bin")
	s, err := file.Open(goodDir, file.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, objstore.Object{Key: objstore.Key{Kind: "cfg", Name: "ok"}, Data: []byte("bin")}); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(goodDir, "snapshot.fks"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw, []byte("FKS1")) {
		t.Fatalf("compacted snapshot.fks header = %q, want FKS1", raw[:min(4, len(raw))])
	}
}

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

func BenchmarkFilePutParallel(b *testing.B) {
	s, err := file.Open(filepath.Join(b.TempDir(), "parallel"), file.Options{CompactOps: 100000})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	var seq atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		id := seq.Add(1)
		obj := objstore.Object{
			Key:  objstore.Key{Scope: "default", Kind: "Route", Name: fmt.Sprintf("worker-%04d", id)},
			Data: []byte(`{"host":"a.example","path":"/"}`),
		}
		for pb.Next() {
			if _, err := s.Put(ctx, obj); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func TestOversizeCheckpointPreservesWAL(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "store")
	opts := file.Options{MaxSnapshotBytes: 1024}
	s, err := file.Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	key := objstore.Key{Kind: "cfg", Name: "keep"}
	if _, err := s.Create(ctx, objstore.Object{Key: key}); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(dir, "snapshot.fks")
	before, err := os.ReadFile(snapshot)
	if err != nil {
		t.Fatal(err)
	}

	payload := bytes.Repeat([]byte("b"), int(opts.MaxSnapshotBytes))
	if _, err := s.Put(ctx, objstore.Object{Key: key, Data: payload}); err != nil {
		t.Fatal(err)
	}
	if err := s.Compact(); err == nil {
		t.Fatal("oversized checkpoint accepted")
	}
	if err := s.Close(); err == nil {
		t.Fatal("oversized close checkpoint accepted")
	}
	after, err := os.ReadFile(snapshot)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("prior checkpoint changed: %v", err)
	}
	reopened, err := file.Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	got, err := reopened.Get(ctx, key)
	if err != nil || !bytes.Equal(got.Data, payload) {
		t.Fatalf("WAL update not recovered: %v", err)
	}
	if err := reopened.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close after reducing checkpoint: %v", err)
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

func TestFileRecoversAtomicMultiLeaseApplyAfterAbruptExit(t *testing.T) {
	const envKey = "FASTKIT_OBJSTORE_MULTI_LEASE_CRASH_DIR"
	key := func(name string) objstore.Key { return objstore.Key{Scope: "atomic-lease", Kind: "bundle", Name: name} }
	if dir := os.Getenv(envKey); dir != "" {
		ctx := t.Context()
		s, err := file.Open(dir, file.Options{CompactOps: 10000})
		if err != nil {
			t.Fatal(err)
		}
		var ids []objstore.LeaseID
		for _, ttl := range []time.Duration{11 * time.Second, 17 * time.Second, 23 * time.Second} {
			id, err := s.GrantLease(ctx, ttl)
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		// Keep a legacy single-bind WAL mutation adjacent to the new
		// atomic multi-bind record; both must replay their exact TTLs.
		single, err := s.CreateWithLease(ctx, objstore.Object{Key: key("single")}, ids[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Apply(ctx, []objstore.Change{
			{Object: objstore.Object{Key: key("single"), Revision: single.Revision}, CheckOnly: true},
			{Object: objstore.Object{Key: key("a"), Lease: ids[1]}},
			{Object: objstore.Object{Key: key("b"), Lease: ids[2]}},
			{Object: objstore.Object{Key: key("same-a"), Lease: ids[1]}},
			{Object: objstore.Object{Key: key("unbound")}},
		}); err != nil {
			t.Fatal(err)
		}
		os.Exit(44)
	}
	dir := filepath.Join(t.TempDir(), "atomic")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFileRecoversAtomicMultiLeaseApplyAfterAbruptExit$")
	cmd.Env = append(os.Environ(), envKey+"="+dir)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 44 {
		t.Fatalf("child exit: %v %s", err, out)
	}
	s, err := file.Open(dir, file.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	ctx := t.Context()
	objects := make(map[string]objstore.Object)
	for _, name := range []string{"single", "a", "b", "same-a", "unbound"} {
		o, err := s.Get(ctx, key(name))
		if err != nil {
			t.Fatalf("replay %s: %v", name, err)
		}
		objects[name] = o
	}
	if a, b, c := objects["a"], objects["b"], objects["same-a"]; a.Revision != b.Revision || a.Revision != c.Revision || a.Lease != c.Lease || a.Lease == b.Lease {
		t.Fatal("atomic multi-lease WAL record not replayed consistently")
	}
	s.Lock()
	snap := s.SnapshotLocked()
	s.Unlock()
	ttls := make(map[objstore.LeaseID]time.Duration)
	for _, lease := range snap.ObjectLeases {
		ttls[lease.ID] = lease.TTL
	}
	for name, ttl := range map[string]time.Duration{"single": 11 * time.Second, "a": 17 * time.Second, "b": 23 * time.Second} {
		if got := ttls[objects[name].Lease]; got != ttl {
			t.Errorf("recovered %s TTL = %s want %s", name, got, ttl)
		}
	}
	if err := s.RevokeLease(ctx, objects["a"].Lease); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "same-a"} {
		if _, err := s.Get(ctx, key(name)); !errors.Is(err, objstore.ErrNotFound) {
			t.Fatalf("revoked %s: %v", name, err)
		}
	}
	for _, name := range []string{"single", "b", "unbound"} {
		if _, err := s.Get(ctx, key(name)); err != nil {
			t.Fatalf("unrelated %s: %v", name, err)
		}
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
