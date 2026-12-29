package file_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/file"
	"github.com/fastabc/fastkit/wal"
)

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
	runCrashWriter(t, envKey, dir, 44)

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
	runCrashWriter(t, envKey, dir, 44)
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

func runCrashWriter(t *testing.T, envKey, dir string, code int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), envKey+"="+dir)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != code {
		t.Fatalf("child exit unexpected: %v %s", err, out)
	}
}

// Stop the snapshot at fsync, after the cut, and commit a newer value.
// Both successful and uncertain publication must leave that WAL tail usable.
func TestCheckpointCutRecovery(t *testing.T) {
	for _, failure := range []string{"none", "file", "directory"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			dir := filepath.Join(t.TempDir(), "db")
			entered, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			var armed atomic.Bool
			injected := errors.New("checkpoint sync")
			st, err := file.Open(dir, file.Options{
				SyncFile: func(f *os.File) error {
					if strings.Contains(filepath.Base(f.Name()), ".snapshot.fks.tmp-") && armed.Load() {
						close(entered)
						<-release
						if failure == "file" {
							return injected
						}
					}
					return f.Sync()
				},
				SyncDir: func(d string) error {
					if armed.Load() && filepath.Base(d) == "db" && failure == "directory" {
						return injected
					}
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			defer resume()
			k := objstore.Key{Kind: "cfg", Name: "a"}
			put := func(value string) (objstore.Object, error) {
				return st.Put(ctx, objstore.Object{Key: k, Data: []byte(value), Labels: map[string]string{"v": value}})
			}
			if _, err := put("old"); err != nil {
				t.Fatal(err)
			}
			armed.Store(true)
			result := make(chan error, 1)
			go func() { result <- st.Compact() }()
			select {
			case <-entered:
			case err := <-result:
				t.Fatalf("unexpected early return: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("missing checkpoint")
			}
			written := make(chan error, 1)
			go func() { _, err := put("new"); written <- err }()
			select {
			case err := <-written:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("writer blocked behind snapshot sync")
			}
			resume()
			err = <-result
			armed.Store(false)
			if (failure == "none") != (err == nil) || errors.Is(err, objstore.ErrCommitUncertain) != (failure == "directory") || failure != "none" && !errors.Is(err, injected) {
				t.Fatalf("unexpected checkpoint status: %v", err)
			}
			ro, err := file.OpenReadOnly(dir, file.ReadOnlyOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ro.Close() }()
			got, err := ro.Get(ctx, k)
			if err != nil || got.Revision != 2 || string(got.Data) != "new" || got.Labels["v"] != "new" {
				t.Fatalf("lost post-cut write at revision %d: %v", got.Revision, err)
			}
		})
	}
}
