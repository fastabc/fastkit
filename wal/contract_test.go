package wal

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
