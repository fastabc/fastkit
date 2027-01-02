package wal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/fastabc/fastkit/fsx"
)

func TestWALAppendReplayRotationTruncateAndReset(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "wal")

	var sealed []SegmentMeta
	l, err := Open(dir, Options{
		SegmentMaxBytes: 128,
		OnSegmentSealed: func(m SegmentMeta) error {
			sealed = append(sealed, m)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Exclusive lock prevents a second owner on the same directory.
	if _, err := Open(dir, Options{}); !errors.Is(err, fsx.ErrLocked) {
		t.Fatalf("second Open = %v, want fsx.ErrLocked", err)
	}

	for i := range 10 {
		payload := []byte(fmt.Sprintf("payload-%02d-xxxxxxxxxxxxxxxxxxxx", i))
		seq, err := l.Append(ctx, payload, uint16(i+1), 1)
		if err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		if seq != uint64(i+1) {
			t.Fatalf("seq = %d, want %d", seq, i+1)
		}
	}
	if len(sealed) < 2 {
		t.Fatalf("expected rotation with >=2 sealed segments, got %d", len(sealed))
	}
	if l.LastSeq() != 10 {
		t.Fatalf("LastSeq = %d, want 10", l.LastSeq())
	}

	// Replay from middle sequence.
	var got []Record
	if err := l.Replay(6, func(r Record) error {
		got = append(got, r)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || got[0].Seq != 6 || got[4].Seq != 10 || got[0].Flags != 6 {
		t.Fatalf("unexpected replay: %+v", got)
	}

	// TruncateBefore removes sealed segments below threshold while preserving tail.
	segsBefore := l.Segments()
	removed, err := l.TruncateBefore(segsBefore[len(segsBefore)-1].FirstSeq)
	if err != nil {
		t.Fatal(err)
	}
	if removed != len(segsBefore)-1 {
		t.Fatalf("removed = %d, want %d", removed, len(segsBefore)-1)
	}
	if len(l.Segments()) != 1 {
		t.Fatalf("remaining segments = %d, want 1", len(l.Segments()))
	}

	// Reopen and verify remaining tail survives intact.
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l2, err := Open(dir, Options{SegmentMaxBytes: 128})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l2.Close() }()
	if l2.LastSeq() != 10 {
		t.Fatalf("reopened LastSeq = %d, want 10", l2.LastSeq())
	}
	first, last, err := l2.AppendBatch(ctx, []Record{
		{Flags: 9, BatchCount: 2, Payload: []byte("batch-a")},
		{Flags: 9, BatchCount: 2, Payload: []byte("batch-b")},
	})
	if err != nil || first != 11 || last != 12 {
		t.Fatalf("AppendBatch = (%d, %d, %v)", first, last, err)
	}

	// Reset discards all segments and starts fresh from requested sequence.
	if err := l2.Reset(100); err != nil {
		t.Fatal(err)
	}
	if len(l2.Segments()) != 0 {
		t.Fatalf("segments after Reset = %d", len(l2.Segments()))
	}
	seq, err := l2.Append(ctx, []byte("after-reset"), 1, 1)
	if err != nil || seq != 100 {
		t.Fatalf("Append after Reset = (%d, %v), want 100", seq, err)
	}
}

func TestWALRecoveryTruncatesTornTailAndFailsClosedOnCorruption(t *testing.T) {
	ctx := t.Context()

	t.Run("torn_tail_truncated", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "wal")
		l, err := Open(dir, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.Append(ctx, []byte("good-1"), 1, 1); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Append(ctx, []byte("good-2"), 1, 1); err != nil {
			t.Fatal(err)
		}
		segName := l.Segments()[0].FileName
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}

		// Append a partial third frame (valid header declaring 64 bytes, only 10 written).
		fullFrame := appendEncodedFrame(nil, Record{Seq: 3, Flags: 1, BatchCount: 1, Payload: bytes.Repeat([]byte("z"), 64)})
		f, err := os.OpenFile(filepath.Join(dir, segName), os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(fullFrame[:frameHeaderBytes+10]); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()

		l2, err := Open(dir, Options{})
		if err != nil {
			t.Fatalf("reopen torn tail: %v", err)
		}
		defer func() { _ = l2.Close() }()
		if l2.LastSeq() != 2 {
			t.Fatalf("LastSeq = %d, want 2", l2.LastSeq())
		}
		seq, err := l2.Append(ctx, []byte("good-3"), 1, 1)
		if err != nil || seq != 3 {
			t.Fatalf("append after torn recovery = (%d, %v)", seq, err)
		}
	})

	t.Run("checksum_bitflip_fails_closed", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "wal")
		l, err := Open(dir, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.Append(ctx, []byte("integrity-check"), 1, 1); err != nil {
			t.Fatal(err)
		}
		segPath := filepath.Join(dir, l.Segments()[0].FileName)
		_ = l.Close()

		raw, err := os.ReadFile(segPath)
		if err != nil {
			t.Fatal(err)
		}
		raw[len(raw)-1] ^= 0xFF
		if err := os.WriteFile(segPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir, Options{}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open corrupt CRC = %v, want ErrCorrupt", err)
		}
	})

	t.Run("non_tail_truncation_fails_closed", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "wal")
		l, err := Open(dir, Options{SegmentMaxBytes: 64})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 4 {
			if _, err := l.Append(ctx, bytes.Repeat([]byte{byte('a' + i)}, 40), 1, 1); err != nil {
				t.Fatal(err)
			}
		}
		firstSeg := filepath.Join(dir, l.Segments()[0].FileName)
		_ = l.Close()

		info, err := os.Stat(firstSeg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(firstSeg, info.Size()-5); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir, Options{SegmentMaxBytes: 64}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open truncated non-tail = %v, want ErrCorrupt", err)
		}
	})

	t.Run("fault_injection_sync_rollback_and_uncertain_dir", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "wal")
		var failFile, failDir atomic.Bool
		l, err := Open(dir, Options{
			SyncFile: func(f *os.File) error {
				if failFile.Swap(false) {
					return errors.New("injected file sync error")
				}
				return f.Sync()
			},
			SyncDir: func(d string) error {
				if failDir.Load() {
					return errors.New("injected dir sync error")
				}
				return syncDirPath(d)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()

		failFile.Store(true)
		if _, err := l.Append(ctx, []byte("rolled-back"), 1, 1); err == nil {
			t.Fatal("expected sync error")
		}
		if l.LastSeq() != 0 {
			t.Fatalf("LastSeq advanced on failed SyncFile: %d", l.LastSeq())
		}
		failFile.Store(false)

		failDir.Store(true)
		seq, err := l.Append(ctx, []byte("uncertain-dir"), 1, 1)
		if !errors.Is(err, ErrCommitUncertain) || seq != 1 || l.LastSeq() != seq {
			t.Fatalf("expected ErrCommitUncertain with seq=1, got (%d, %v)", seq, err)
		}
		failDir.Store(false)
		if seq, err := l.Append(ctx, []byte("after-recover"), 1, 1); err != nil || seq != 2 {
			t.Fatalf("subsequent Append = (%d, %v)", seq, err)
		}

		// SyncFile failure rolls back cleanly without corrupting subsequent writes.
		seqBefore := l.LastSeq()
		failFile.Store(true)
		if _, err := l.Append(ctx, []byte("will-rollback"), 1, 1); err == nil || errors.Is(err, ErrCommitUncertain) {
			t.Fatalf("SyncFile rollback err = %v, want non-uncertain error", err)
		}
		failFile.Store(false)
		if l.LastSeq() != seqBefore {
			t.Fatalf("LastSeq advanced on rollback: got %d, want %d", l.LastSeq(), seqBefore)
		}
		seqNext, err := l.Append(ctx, []byte("after-rollback"), 1, 1)
		if err != nil || seqNext != seqBefore+1 {
			t.Fatalf("Append after rollback = (%d, %v), want %d", seqNext, err, seqBefore+1)
		}

		// SyncDir failure when creating a new rotated segment escalates to ErrCommitUncertain.
		if err := l.Rotate(); err != nil {
			t.Fatal(err)
		}
		failDir.Store(true)
		if _, err := l.Append(ctx, []byte("dir-fail"), 1, 1); !errors.Is(err, ErrCommitUncertain) {
			t.Fatalf("SyncDir failure err = %v, want ErrCommitUncertain", err)
		}
		failDir.Store(false)

	})
}

func TestWALAbruptProcessExitCrashRecovery(t *testing.T) {
	const envKey = "FASTKIT_WAL_CRASH_TEST_DIR"
	if dir := os.Getenv(envKey); dir != "" {
		l, err := Open(dir, Options{})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 5 {
			if _, err := l.Append(context.Background(), []byte(fmt.Sprintf("crash-%d", i)), 7, 1); err != nil {
				t.Fatal(err)
			}
		}
		os.Exit(42)
	}

	dir := filepath.Join(t.TempDir(), "crash-wal")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWALAbruptProcessExitCrashRecovery$")
	cmd.Env = append(os.Environ(), envKey+"="+dir)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("child exited unexpectedly: %v %s", err, out)
	}

	l, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if l.LastSeq() != 5 {
		t.Fatalf("recovered LastSeq = %d, want 5", l.LastSeq())
	}
	var count int
	if err := l.Replay(1, func(r Record) error {
		want := fmt.Sprintf("crash-%d", count)
		if string(r.Payload) != want || r.Flags != 7 {
			return fmt.Errorf("record %d mismatch: %+v", count, r)
		}
		count++
		return nil
	}); err != nil || count != 5 {
		t.Fatalf("replay count=%d err=%v", count, err)
	}
}

func TestWALConcurrentGroupCommit(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "gc-wal")
	var syncCalls atomic.Int64
	l, err := Open(dir, Options{
		SegmentMaxBytes: 64 << 10,
		SyncFile: func(f *os.File) error {
			syncCalls.Add(1)
			return f.Sync()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()

	const (
		workers = 24
		perWork = 8
	)
	var wg sync.WaitGroup
	errs := make(chan error, workers*perWork)
	seqs := make(chan uint64, workers*perWork)
	for w := range workers {
		wg.Go(func() {
			for i := range perWork {
				seq, err := l.Append(ctx, []byte(fmt.Sprintf("w%02d-i%02d", w, i)), 1, 1)
				if err != nil {
					errs <- err
					return
				}
				seqs <- seq
			}
		})
	}
	wg.Wait()
	close(errs)
	close(seqs)
	for err := range errs {
		t.Fatal(err)
	}

	seen := make(map[uint64]bool, workers*perWork)
	for s := range seqs {
		if seen[s] {
			t.Fatalf("duplicate seq %d", s)
		}
		seen[s] = true
	}
	if len(seen) != workers*perWork {
		t.Fatalf("got %d unique seqs, want %d", len(seen), workers*perWork)
	}
	if l.LastSeq() != workers*perWork {
		t.Fatalf("LastSeq = %d, want %d", l.LastSeq(), workers*perWork)
	}
	t.Logf("group commit: %d appends completed in %d fsyncs", workers*perWork, syncCalls.Load())

	if runtime.GOOS != "windows" {
		if _, err := Open("relative/path", Options{}); err == nil {
			t.Fatal("accepted relative WAL path")
		}
	}
}

func TestWALRotateAndTruncateBefore(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "rotate-wal")
	var sealed []SegmentMeta
	l, err := Open(dir, Options{
		OnSegmentSealed: func(m SegmentMeta) error {
			sealed = append(sealed, m)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Rotating an empty log is a safe no-op.
	if err := l.Rotate(); err != nil || len(sealed) != 0 {
		t.Fatalf("empty Rotate = %v, sealed=%d", err, len(sealed))
	}

	first, last, err := l.AppendBatch(ctx, []Record{
		{Flags: 1, Payload: []byte("e1")},
		{Flags: 1, Payload: []byte("e2")},
		{Flags: 1, Payload: []byte("e3")},
	})
	if err != nil || first != 1 || last != 3 {
		t.Fatalf("AppendBatch = (%d, %d, %v)", first, last, err)
	}
	// Active unsealed segment is protected from TruncateBefore.
	if n, err := l.TruncateBefore(4); err != nil || n != 0 {
		t.Fatalf("TruncateBefore on active segment = (%d, %v), want 0", n, err)
	}
	// Rotate seals the active segment and invokes OnSegmentSealed once.
	if err := l.Rotate(); err != nil || len(sealed) != 1 || sealed[0].LastSeq != 3 {
		t.Fatalf("Rotate = %v, sealed=%+v", err, sealed)
	}
	if err := l.Rotate(); err != nil || len(sealed) != 1 {
		t.Fatalf("idempotent Rotate = %v, sealed=%d", err, len(sealed))
	}
	// Now TruncateBefore reclaims the rotated segment cleanly.
	if n, err := l.TruncateBefore(4); err != nil || n != 1 {
		t.Fatalf("TruncateBefore after Rotate = (%d, %v), want 1", n, err)
	}
	if segs := l.Segments(); len(segs) != 0 {
		t.Fatalf("Segments after TruncateBefore = %+v, want empty", segs)
	}
	// Next write creates a fresh segment continuing strictly at seq 4.
	seq4, err := l.Append(ctx, []byte("e4"), 1, 1)
	if err != nil || seq4 != 4 {
		t.Fatalf("Append after Rotate+TruncateBefore = (%d, %v), want 4", seq4, err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen confirms only seq 4 survives and LastSeq == 4.
	l2, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l2.Close() }()
	if l2.LastSeq() != 4 {
		t.Fatalf("reopened LastSeq = %d, want 4", l2.LastSeq())
	}
	var got []uint64
	if err := l2.Replay(1, func(r Record) error {
		got = append(got, r.Seq)
		return nil
	}); err != nil || len(got) != 1 || got[0] != 4 {
		t.Fatalf("reopened Replay = (%v, %v), want [4]", got, err)
	}
}

func BenchmarkWALAppendParallelGroupCommit(b *testing.B) {
	dir := filepath.Join(b.TempDir(), "bench-wal")
	l, err := Open(dir, Options{SegmentMaxBytes: 32 << 20})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = l.Close() })
	payload := bytes.Repeat([]byte("m"), 256)
	ctx := context.Background()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := l.Append(ctx, payload, 1, 1); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
