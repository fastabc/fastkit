package file_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/fastabc/fastkit/fsx"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/conformance"
	"github.com/fastabc/fastkit/objstore/file"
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
	if _, err := file.Open(dir); !errors.Is(err, fsx.ErrLocked) {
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

	s2, err := file.Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	objs, err := s2.List(ctx, objstore.Range{Scope: "acme", Kind: "route"})
	if err != nil || len(objs) != 7 {
		t.Fatalf("reopened list = (%d, %v), want 7", len(objs), err)
	}
	_ = s2.Close()

	// Empty (0-byte) snapshot.json fails closed on reopen.
	if err := os.WriteFile(filepath.Join(dir, "snapshot.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Open(dir); !errors.Is(err, file.ErrCorruptSnapshot) {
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

	s, err := file.Open(dir)
	if err != nil {
		t.Fatalf("reopen after crash: %v", err)
	}
	defer s.Close()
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
	s1, err := file.Open(dir)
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

	s2, err := file.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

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
