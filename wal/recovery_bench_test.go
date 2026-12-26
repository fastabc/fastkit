package wal

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWALConcurrentCloseVsMaintenanceNoPanic(t *testing.T) {
	for range 8 {
		dir := filepath.Join(t.TempDir(), "race-close")
		l, err := Open(dir, Options{SegmentMaxBytes: 4096})
		if err != nil {
			t.Fatal(err)
		}
		ctx := t.Context()
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 12 {
					_, err := l.Append(ctx, bytes.Repeat([]byte("a"), 256), 1, 1)
					if errors.Is(err, ErrClosed) {
						return
					}
				}
			}()
		}
		wg.Add(3)
		go func() {
			defer wg.Done()
			for range 6 {
				if err := l.Rotate(); errors.Is(err, ErrClosed) {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range 6 {
				if _, err := l.TruncateBefore(l.LastSeq()); errors.Is(err, ErrClosed) {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for range 6 {
				if err := l.Sync(); errors.Is(err, ErrClosed) {
					return
				}
			}
		}()
		time.Sleep(time.Millisecond)
		if err := l.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		wg.Wait()
	}
}

func TestWALGroupCommitMaxWaitEarlyWakeupAndRollback(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "gc-wait")
	var failFile, failDir atomic.Bool
	l, err := Open(dir, Options{
		GroupCommitMaxBatch: 2,
		GroupCommitMaxWait:  2 * time.Second,
		SyncFile: func(f *os.File) error {
			if failFile.Load() {
				return errors.New("injected sync file")
			}
			return f.Sync()
		},
		SyncDir: func(string) error {
			if failDir.Load() {
				return errors.New("injected sync dir")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()

	// Reaching GroupCommitMaxBatch=2 must wake immediately instead of sleeping 2s.
	start := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := l.Append(ctx, []byte("fast-batch"), 1, 1)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Append batch err: %v", err)
		}
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("GroupCommitMaxWait did not wake early on full batch: %v", elapsed)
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
}

func TestWALTornSegmentHeaderZeroTailAndOnSegmentSealedNoDeadlock(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "torn-hdr")

	var sealedStats Stats
	var lRef *Log
	l, err := Open(dir, Options{
		OnSegmentSealed: func(m SegmentMeta) error {
			// Must NOT deadlock calling public read methods from inside callback.
			_ = lRef.Segments()
			sealedStats = lRef.Stats()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	lRef = l
	if _, err := l.Append(ctx, []byte("rec-1"), 1, 1); err != nil {
		t.Fatal(err)
	}
	if err := l.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := l.Rotate(); err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if sealedStats.LastSeq != 1 || sealedStats.TotalBytes == 0 {
		t.Fatalf("Stats from OnSegmentSealed = %+v", sealedStats)
	}
	st := l.Stats()
	if st.Segments != 1 || st.ActiveBytes != 0 || st.LastSeq != 1 {
		t.Fatalf("Stats after Rotate = %+v", st)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	// Case 1: Tail segment with preallocated all-zero tail is truncated cleanly on Open.
	seg1 := filepath.Join(dir, segmentFileName(1))
	f, err := os.OpenFile(seg1, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(make([]byte, 64)); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	lZero, err := Open(dir, Options{})
	if err != nil {
		t.Fatalf("Open with zero tail on tail segment: %v", err)
	}
	if err := lZero.Close(); err != nil {
		t.Fatal(err)
	}

	// Case 2: Torn <16B header on a newly rotated tail segment is removed on Open.
	seg2 := filepath.Join(dir, segmentFileName(2))
	if err := os.WriteFile(seg2, []byte("FKWAL"), 0o600); err != nil {
		t.Fatal(err)
	}

	l2, err := Open(dir, Options{})
	if err != nil {
		t.Fatalf("Open with torn tail segment header: %v", err)
	}
	defer func() { _ = l2.Close() }()
	if _, err := os.Stat(seg2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("torn tail segment header was not removed: %v", err)
	}
	var got [][]byte
	if err := l2.Replay(1, func(r Record) error {
		got = append(got, append([]byte(nil), r.Payload...))
		return nil
	}); err != nil || len(got) != 1 || string(got[0]) != "rec-1" {
		t.Fatalf("Replay after torn recovery = (%q, %v)", got, err)
	}
}

func seedBenchmarkWAL(b *testing.B, count int) string {
	b.Helper()
	dir := filepath.Join(b.TempDir(), "wal-10k")
	l, err := Open(dir, Options{
		SegmentMaxBytes: 32 << 20,
		SyncFile:        func(*os.File) error { return nil },
		SyncDir:         func(string) error { return nil },
	})
	if err != nil {
		b.Fatal(err)
	}
	payload := bytes.Repeat([]byte("x"), 128)
	batch := make([]Record, 100)
	for i := range batch {
		batch[i] = Record{Flags: 1, BatchCount: 1, Payload: payload}
	}
	ctx := context.Background()
	for written := 0; written < count; written += len(batch) {
		if _, _, err := l.AppendBatch(ctx, batch); err != nil {
			b.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		b.Fatal(err)
	}
	return dir
}

func BenchmarkWALOpenRecovery10k(b *testing.B) {
	dir := seedBenchmarkWAL(b, 10_000)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		l, err := Open(dir, Options{SegmentMaxBytes: 32 << 20})
		if err != nil {
			b.Fatal(err)
		}
		if err := l.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWALReplay10k(b *testing.B) {
	dir := seedBenchmarkWAL(b, 10_000)
	l, err := Open(dir, Options{SegmentMaxBytes: 32 << 20})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = l.Close() })
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		var n int
		if err := l.Replay(1, func(r Record) error {
			n++
			return nil
		}); err != nil || n != 10_000 {
			b.Fatalf("Replay = (%d, %v)", n, err)
		}
	}
}
