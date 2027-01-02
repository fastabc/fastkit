package file_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

	var failFile atomic.Bool
	injected := errors.New("injected WAL file sync failure")
	backgroundCheckpoint := make(chan struct{}, 1)
	s, err := file.Open(dir, file.Options{
		CompactOps: 4,
		SyncFile: func(f *os.File) error {
			name := filepath.Base(f.Name())
			// Compaction can sync a snapshot concurrently with the WAL write.
			// Only the intended WAL sync may consume the one-shot failure.
			if strings.HasSuffix(name, ".wal") && failFile.Swap(false) {
				return injected
			}
			if err := f.Sync(); err != nil {
				return err
			}
			if strings.HasPrefix(name, ".snapshot.fks.tmp-") {
				select {
				case backgroundCheckpoint <- struct{}{}:
				default:
				}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = s.Close() })

	// Second open on same dir is rejected by exclusive lock.
	if second, err := file.Open(dir, file.Options{}); !errors.Is(err, fsx.ErrLocked) {
		if second != nil {
			_ = second.Close()
		}
		t.Fatalf("second Open = %v, want fsx.ErrLocked", err)
	}

	// Write enough mutations to exercise both WAL append and automatic compaction.
	for i := range 7 {
		k := objstore.Key{Scope: "acme", Kind: "route", Name: fmt.Sprintf("r-%02d", i)}
		if _, err := s.Create(ctx, objstore.Object{Key: k, Data: []byte(fmt.Sprintf("v-%d", i))}); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
	}

	// Establish that automatic compaction ran without an explicit Compact.
	select {
	case <-backgroundCheckpoint:
	case <-time.After(5 * time.Second):
		t.Fatal("automatic checkpoint did not run")
	}

	// SyncFile failure rolls back in-memory mutation cleanly.
	failFile.Store(true)
	if _, err := s.Create(ctx, objstore.Object{
		Key:  objstore.Key{Scope: "acme", Kind: "route", Name: "rolled-back"},
		Data: []byte("no"),
	}); !errors.Is(err, injected) || errors.Is(err, objstore.ErrCommitUncertain) {
		t.Fatalf("expected confirmed rollback of injected WAL sync failure: %v", err)
	}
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
	t.Cleanup(func() { _ = s2.Close() })
	objs, err := s2.List(ctx, objstore.Range{Scope: "acme", Kind: "route"})
	if err != nil || len(objs) != 7 {
		t.Fatalf("reopened list = (%d, %v), want 7", len(objs), err)
	}
	if err := s2.Close(); err != nil {
		t.Fatalf("Close reopened store: %v", err)
	}

	// Empty (0-byte) snapshot.fks fails closed on reopen.
	if err := os.WriteFile(filepath.Join(dir, "snapshot.fks"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Open(dir, file.Options{}); !errors.Is(err, file.ErrCorruptSnapshot) {
		t.Fatalf("empty snapshot Open = %v, want ErrCorruptSnapshot", err)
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
