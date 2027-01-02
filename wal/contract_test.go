package wal

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestOpenRefusesUnknownSyncModeBeforeCreatingPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new")
	if l, err := Open(dir, Options{SyncMode: 42}); err == nil {
		_ = l.Close()
		t.Fatal("accepted unknown sync mode")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected path mutation: %v", err)
	}
}

func TestBatchCrashRecoveryIsFrameAligned(t *testing.T) {
	for _, cut := range []int{0, frameHeaderBytes - 1, frameHeaderBytes, frameHeaderBytes + 2, frameHeaderBytes + 3} {
		t.Run(fmt.Sprint(cut), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "wal")
			l, err := Open(dir, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = l.AppendBatch(t.Context(), []Record{{Payload: []byte("one")}, {Payload: []byte("two")}}); err != nil {
				t.Fatal(err)
			}
			seg := l.Segments()[0]
			if err = l.Close(); err != nil {
				t.Fatal(err)
			}
			if err = os.Truncate(filepath.Join(dir, seg.FileName), int64(segmentHeaderBytes+frameHeaderBytes+3+cut)); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				l, err = Open(dir, Options{})
				if err != nil {
					t.Fatal(err)
				}
				var got []byte
				if err = l.Replay(1, func(r Record) error { got = append(got, r.Payload...); return nil }); err != nil {
					t.Fatal(err)
				}
				want := []byte("one")
				if cut == frameHeaderBytes+3 {
					want = []byte("onetwo")
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("replay %q, want %q", got, want)
				}
				if err = l.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestReplayPinsStreamButReleasesWriterAndInspection(t *testing.T) {
	for _, op := range []string{"prune", "reset", "close"} {
		t.Run(op, func(t *testing.T) {
			l, err := Open(filepath.Join(t.TempDir(), "wal"), Options{SegmentMaxBytes: 42})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = l.Close() }()
			for range 3 {
				if _, err = l.Append(t.Context(), []byte("record"), 0, 1); err != nil {
					t.Fatal(err)
				}
			}
			entered, release := make(chan struct{}), make(chan struct{})
			var released bool
			defer func() {
				if !released {
					close(release)
				}
			}()
			finished := make(chan error, 1)
			go func() {
				var n uint64
				err := l.Replay(1, func(r Record) error {
					n++
					if r.Seq != n {
						return fmt.Errorf("seq %d want %d", r.Seq, n)
					}
					if n == 1 {
						l.Stats()
						l.Segments()
						close(entered)
						<-release
					}
					return nil
				})
				if err == nil && n != 3 {
					err = fmt.Errorf("read snapshot included %d records", n)
				}
				finished <- err
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("read-only callback blocked")
			}
			if _, err = l.Append(t.Context(), []byte("later"), 0, 1); err != nil {
				t.Fatal(err)
			}
			if err = l.Rotate(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			started := make(chan struct{})
			go func() {
				close(started)
				var err error
				switch op {
				case "prune":
					_, err = l.TruncateBefore(99)
				case "reset":
					err = l.Reset(99)
				case "close":
					err = l.Close()
				}
				done <- err
			}()
			<-started
			select {
			case <-done:
				t.Fatal("destructive operation completed while streaming")
			case <-time.After(10 * time.Millisecond):
			}
			close(release)
			released = true
			if err = <-finished; err != nil {
				t.Fatal(err)
			}
			if err = <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A failed activation must not return a writable log or mistake now-existing
// 0700 ancestors for durable directories on the next attempt.
func TestDirectoryReachabilityBeforeAppendAndRetry(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(root, "parent")
	b := filepath.Join(a, "state")
	dir := filepath.Join(b, "wal")
	injected := errors.New("directory activation failed")
	var calls []string
	fail := true
	opts := Options{SyncDir: func(path string) error {
		calls = append(calls, path)
		if fail && path == a {
			return injected
		}
		return nil
	}}
	if l, err := Open(dir, opts); !errors.Is(err, injected) || l != nil {
		if l != nil {
			_ = l.Close()
		}
		t.Fatalf("open before durable path: %v", err)
	}
	if len(calls) != 3 || calls[0] != dir || calls[1] != b || calls[2] != a {
		t.Fatalf("first open sync order: %v", calls)
	}
	fail = false
	calls = nil
	l, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if len(calls) < 4 || calls[0] != dir || calls[1] != b || calls[2] != a || calls[3] != root {
		t.Fatalf("retry must sync full previously-created chain: %v", calls)
	}
	before := len(calls)
	if _, err := l.Append(t.Context(), []byte("record"), 1, 1); err != nil {
		t.Fatal(err)
	}
	if len(calls) != before+1 || calls[before] != dir {
		t.Fatalf("segment sync order: %v", calls)
	}
}

func TestSyncNoneDefersDirectoryReachabilityUntilSync(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "wal")
	var calls []string
	l, err := Open(dir, Options{SyncMode: SyncNone, SyncDir: func(path string) error {
		calls = append(calls, path)
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if _, err := l.Append(t.Context(), []byte("record"), 1, 1); err != nil || len(calls) != 0 {
		t.Fatalf("SyncNone implicitly flushed directories: %v %v", calls, err)
	}
	if err := l.Sync(); err != nil {
		t.Fatal(err)
	}
	if len(calls) < 3 || calls[0] != dir || calls[1] != dir || calls[2] != root {
		t.Fatalf("explicit Sync must sync segment and directory reachability: %v", calls)
	}
}

func TestSequenceExhaustionDoesNotWrite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "wal")
	sealed := 0
	opts := Options{NextSeq: math.MaxUint64, SegmentMaxBytes: 1, OnSegmentSealed: func(SegmentMeta) error { sealed++; return nil }}
	l, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	if _, _, err := l.AppendBatch(t.Context(), []Record{{}, {}}); err == nil || len(l.Segments()) != 0 {
		t.Fatalf("overflowing batch was written: %v %v", err, l.Segments())
	}
	if seq, err := l.Append(t.Context(), nil, 0, 1); err != nil || seq != math.MaxUint64 {
		t.Fatalf("last legal append: %d %v", seq, err)
	}
	check := func() {
		t.Helper()
		before := l.Segments()
		if _, err := l.Append(t.Context(), nil, 0, 1); err == nil || l.LastSeq() != math.MaxUint64 || sealed != 0 || !slices.Equal(before, l.Segments()) {
			t.Fatalf("exhausted append modified log: %v %+v", err, l.Stats())
		}
		var seen []uint64
		if err := l.Replay(0, func(r Record) error { seen = append(seen, r.Seq); return nil }); err != nil || !slices.Equal(seen, []uint64{math.MaxUint64}) {
			t.Fatalf("replay: %v, %v", seen, err)
		}
	}
	check()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l, err = Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	check()
	if err := l.Reset(100); err != nil {
		t.Fatal(err)
	}
	if seq, err := l.Append(t.Context(), nil, 0, 1); err != nil || seq != 100 {
		t.Fatalf("append after explicit reset: %d, %v", seq, err)
	}
}

func TestPartialSegmentRemovalKeepsSurvivors(t *testing.T) {
	for _, op := range []string{"truncate", "reset"} {
		t.Run(op, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "wal")
			l, err := Open(dir, Options{SegmentMaxBytes: 1})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = l.Close() }()
			for range 3 {
				if _, err := l.Append(t.Context(), nil, 0, 1); err != nil {
					t.Fatal(err)
				}
			}
			before := l.Segments()
			// A nonempty directory at the name of a sealed segment gives a
			// deterministic unlink failure on Unix and Windows.
			blocked := filepath.Join(dir, before[1].FileName)
			saved := blocked + ".saved"
			if err := os.Rename(blocked, saved); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(blocked, 0700); err != nil {
				t.Fatal(err)
			}
			child := filepath.Join(blocked, "block")
			if err := os.WriteFile(child, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if op == "truncate" {
				n, err := l.TruncateBefore(4)
				if n != 1 || err == nil {
					t.Fatalf("partial prune: %d %v", n, err)
				}
			} else if err := l.Reset(1); err == nil {
				t.Fatal("reset accepted partial removal")
			}
			if !slices.Equal(l.Segments(), before[1:]) || l.LastSeq() != 3 {
				t.Fatalf("forgot surviving segments: %+v", l.Stats())
			}
			if err := os.Remove(child); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(blocked); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(saved, blocked); err != nil {
				t.Fatal(err)
			}
			var got []uint64
			if err := l.Replay(0, func(r Record) error { got = append(got, r.Seq); return nil }); err != nil || !slices.Equal(got, []uint64{2, 3}) {
				t.Fatalf("remaining records = %v %v", got, err)
			}
			if err := l.Reset(1); err != nil {
				t.Fatal(err)
			}
			if seq, err := l.Append(t.Context(), nil, 0, 1); err != nil || seq != 1 {
				t.Fatalf("retry reset: %d %v", seq, err)
			}
		})
	}
}

func TestPartialPruneRetriesDirectorySync(t *testing.T) {
	var unavailable bool
	injected := errors.New("directory sync unavailable")
	l, err := Open(filepath.Join(t.TempDir(), "wal"), Options{SyncDir: func(string) error {
		if unavailable {
			return injected
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if _, err := l.Append(t.Context(), nil, 0, 1); err != nil {
		t.Fatal(err)
	}
	if err := l.Rotate(); err != nil {
		t.Fatal(err)
	}
	unavailable = true
	for _, removed := range []int{1, 0} {
		n, err := l.TruncateBefore(2)
		if n != removed || !errors.Is(err, ErrCommitUncertain) || !errors.Is(err, injected) {
			t.Fatalf("removed=%d, error=%v; want %d and uncertain sync", n, err, removed)
		}
	}
	if err := l.Reset(100); !errors.Is(err, injected) || l.LastSeq() != 1 {
		t.Fatalf("reset after pending sync moved sequence: %d %v", l.LastSeq(), err)
	}
	unavailable = false
	if n, err := l.TruncateBefore(2); n != 0 || err != nil {
		t.Fatalf("retry: %d %v", n, err)
	}
	if err := l.Reset(100); err != nil || l.LastSeq() != 99 {
		t.Fatalf("reset: %d %v", l.LastSeq(), err)
	}
}

func TestUnconfirmedRollbackStopsIOUntilReopen(t *testing.T) {
	for _, seeded := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing-segment=%t", seeded), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "wal")
			// On a new segment, directory sync confirms its unlink. On an existing
			// segment, a second file sync confirms the truncated length.
			unavailable := false
			injected := errors.New("rollback sync unavailable")
			l, err := Open(dir, Options{
				SyncFile: func(f *os.File) error {
					if unavailable {
						return injected
					}
					return f.Sync()
				},
				SyncDir: func(dir string) error {
					if unavailable {
						return injected
					}
					return syncDirPath(dir)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = l.Close() }()
			if seeded {
				if _, err := l.Append(t.Context(), nil, 0, 1); err != nil {
					t.Fatal(err)
				}
			}
			last := l.LastSeq()
			unavailable = true
			if seq, err := l.Append(t.Context(), nil, 0, 1); seq != 0 || !errors.Is(err, ErrCommitUncertain) || !errors.Is(err, injected) {
				t.Fatalf("receipt: %d %v", seq, err)
			}
			unavailable = false
			for _, op := range []func() error{
				func() error { _, err := l.Append(t.Context(), nil, 0, 1); return err },
				l.Sync, l.Rotate, func() error { _, err := l.TruncateBefore(math.MaxUint64); return err },
				func() error { return l.Reset(9) }, func() error { return l.Replay(0, func(Record) error { return nil }) },
			} {
				if err := op(); !errors.Is(err, ErrCommitUncertain) || !errors.Is(err, injected) {
					t.Fatalf("expected sticky failure, got %v", err)
				}
			}
			if l.LastSeq() != last {
				t.Fatalf("advanced watermark %d", l.LastSeq())
			}
			if err = l.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(dir, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reopened.Close() }()
			if seq, err := reopened.Append(t.Context(), nil, 0, 1); err != nil || seq != last+1 {
				t.Fatalf("recovered: %d %v", seq, err)
			}
		})
	}
}
