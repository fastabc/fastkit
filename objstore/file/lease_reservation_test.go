package file_test

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastabc/fastkit/fsx"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/file"
)

func TestLeaseReservationSnapshotAndRetiredIdentity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	var syncs atomic.Int64
	opts := file.Options{SyncFile: func(f *os.File) error { syncs.Add(1); return f.Sync() }}
	s, err := file.Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	ids := make(chan objstore.LeaseID, 20)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			id, err := s.GrantLease(t.Context(), time.Minute)
			if err != nil {
				t.Error(err)
				return
			}
			ids <- id
		})
	}
	wg.Wait()
	close(ids)
	seen := make(map[objstore.LeaseID]bool)
	for id := range ids {
		if seen[id] {
			t.Fatal("duplicate", id)
		}
		seen[id] = true
		if err = s.RevokeLease(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	if syncs.Load() != 1 {
		t.Errorf("got %d WAL file syncs, expected one block reservation", syncs.Load())
	}
	if err = s.Compact(); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = file.Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	live, err := s.GrantLease(t.Context(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for old := range seen {
		if live == old {
			t.Fatal("retired identity reused")
		}
		if err = s.RevokeLease(t.Context(), old); !errors.Is(err, objstore.ErrLeaseNotFound) {
			t.Fatalf("stale revoke: %v", err)
		}
	}
	if err = s.KeepAlive(t.Context(), live); err != nil {
		t.Fatal(err)
	}
}

func TestLeaseReservationReplaysAfterAbruptExit(t *testing.T) {
	const env = "FASTKIT_TEST_LEASE_CRASH_DIR"
	k := objstore.Key{Kind: "state", Name: "id"}
	if dir := os.Getenv(env); dir != "" {
		s, err := file.Open(dir, file.Options{})
		if err != nil {
			t.Fatal(err)
		}
		id, err := s.GrantLease(t.Context(), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.RevokeLease(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		if _, err = s.Put(t.Context(), objstore.Object{Key: k, Data: []byte(fmt.Sprint(id))}); err != nil {
			t.Fatal(err)
		}
		os.Exit(47)
	}
	dir := filepath.Join(t.TempDir(), "db")
	runCrashWriter(t, env, dir, 47)
	s, err := file.Open(dir, file.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	v, err := s.Get(t.Context(), k)
	if err != nil {
		t.Fatal(err)
	}
	old, err := strconv.ParseInt(string(v.Data), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.GrantLease(t.Context(), time.Minute)
	if err != nil || int64(id) <= old {
		t.Fatal("reservation lost", old, id, err)
	}
}

func TestLegacySnapshotLiveLeaseAndFirstReserveFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// FKS1 from the previous schema, deliberately without an allocator watermark.
	meta := []byte(`{"version":1,"logSeq":1,"objects":[{"Key":{"Scope":"t","Kind":"k","Name":"n"},"Revision":1,"lease":7}],"objectLeases":[{"id":7,"ttl":60000000000}]}`)
	raw := binary.BigEndian.AppendUint32([]byte("FKS1"), uint32(len(meta)))
	raw = append(raw, meta...)
	raw = binary.BigEndian.AppendUint32(raw, 1)
	raw = append(raw, 'x')
	if err := os.WriteFile(filepath.Join(dir, "snapshot.fks"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	var failed atomic.Bool
	injected := errors.New("reservation sync failed")
	s, err := file.Open(dir, file.Options{SyncFile: func(f *os.File) error {
		if !failed.Swap(true) {
			return injected
		}
		return f.Sync()
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err = s.KeepAlive(t.Context(), 7); err != nil {
		t.Fatal("legacy lease", err)
	}
	if id, err := s.GrantLease(t.Context(), time.Minute); !errors.Is(err, injected) || id != 0 {
		t.Fatal("failed reservation exposed ID", id, err)
	}
	if id, err := s.GrantLease(t.Context(), time.Minute); err != nil || id <= 7 {
		t.Fatal(id, err)
	}
	obj, err := s.Get(t.Context(), objstore.Key{Scope: "t", Kind: "k", Name: "n"})
	if err != nil || obj.Lease != 7 || string(obj.Data) != "x" {
		t.Fatal(obj, err)
	}
}

func TestLeaseReservationRefillExpiryAndUncertainBarrier(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	var failDir, active atomic.Bool
	var syncs atomic.Int64
	injected := errors.New("injected directory sync")
	s, err := file.Open(dir, file.Options{
		SyncDir: func(d string) error {
			if active.Load() && failDir.CompareAndSwap(true, false) {
				return injected
			}
			// Match the backend's platform policy: Unix fsyncs directories;
			// platforms without directory fsync can still test fault injection.
			if err := fsx.SyncDir(d); !errors.Is(err, errors.ErrUnsupported) {
				return err
			}
			return nil
		},
		SyncFile: func(f *os.File) error { syncs.Add(1); return f.Sync() },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	failDir.Store(true)
	active.Store(true)
	if id, err := s.GrantLease(t.Context(), time.Hour); id != 0 || !errors.Is(err, injected) || !errors.Is(err, objstore.ErrCommitUncertain) {
		t.Fatalf("uncertain grant exposed an identity: id=%d err=%v", id, err)
	}
	expired, err := s.GrantLease(t.Context(), time.Nanosecond)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond) // also expire on platforms with coarse clocks
	if err := s.KeepAlive(t.Context(), expired); !errors.Is(err, objstore.ErrLeaseNotFound) {
		t.Fatalf("expired grant: %v", err)
	}
	before := syncs.Load()
	var last objstore.LeaseID
	for range 1024 {
		id, err := s.GrantLease(t.Context(), time.Hour)
		if err != nil || id <= expired || id <= last {
			t.Fatalf("grant after expiry: %d %v", id, err)
		}
		last = id
	}
	if delta := syncs.Load() - before; delta != 1 {
		t.Fatalf("refill used %d file syncs; want one", delta)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := file.Open(dir, file.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	id, err := reopened.GrantLease(t.Context(), time.Hour)
	if err != nil || id <= last {
		t.Fatal("reservation did not survive reopen", id, last, err)
	}
	if err := reopened.RevokeLease(t.Context(), expired); !errors.Is(err, objstore.ErrLeaseNotFound) {
		t.Fatal(err)
	}
}

// A fresh nested DB has no durable reservation until the entries for the
// store AND wal directories are durable. An initialization fault must leave
// no usable store handle, and retry must not skip the visible directories.
func TestLeaseReservationRequiresDurableDirectoryChain(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(root, "new-parent")
	dir := filepath.Join(parent, "db")
	walDir := filepath.Join(dir, "wal")
	injected := errors.New("parent sync unavailable")
	fail := true
	var paths []string
	opts := file.Options{SyncDir: func(path string) error {
		paths = append(paths, path)
		if fail && path == parent {
			return injected
		}
		return nil
	}}
	if s, err := file.Open(dir, opts); !errors.Is(err, injected) || s != nil {
		if s != nil {
			_ = s.Close()
		}
		t.Fatalf("open returned a handle before directory sync: %v", err)
	}
	if len(paths) != 3 || paths[0] != walDir || paths[1] != dir || paths[2] != parent {
		t.Fatalf("fresh directory sync order: %v", paths)
	}
	paths = nil
	fail = false
	s, err := file.Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if len(paths) < 4 || paths[0] != walDir || paths[1] != dir || paths[2] != parent || paths[3] != root {
		t.Fatalf("retry skipped directory reachability: %v", paths)
	}
	id, err := s.GrantLease(t.Context(), time.Hour)
	if err != nil || id <= 0 {
		t.Fatalf("grant after successful activation: %d %v", id, err)
	}
}
