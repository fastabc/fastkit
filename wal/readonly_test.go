package wal

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/fastabc/fastkit/fsx"
)

func TestHasSegmentsAndReplayReadOnlyNoSideEffects(t *testing.T) {
	ctx := t.Context()
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	has, err := HasSegments(missing, ReadOnlyOptions{Owner: fsx.OwnerCurrentUser})
	if err != nil || has {
		t.Fatalf("HasSegments(missing) = (%v, %v), want (false, nil)", has, err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("HasSegments created missing directory: %v", err)
	}
	if _, err := ReplayReadOnly(missing, ReadOnlyOptions{}, 1, nil); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReplayReadOnly(missing) = %v, want ErrNotExist", err)
	}

	dir := filepath.Join(t.TempDir(), "wal")
	w, err := Open(dir, Options{SegmentMaxBytes: 128})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()

	for i := range 6 {
		if _, err := w.Append(ctx, []byte("payload-entry-0123456789"), uint16(i+1), 1); err != nil {
			t.Fatal(err)
		}
	}

	// While live writer holds the exclusive directory lock, HasSegments and ReplayReadOnly succeed.
	has, err = HasSegments(dir, ReadOnlyOptions{Owner: fsx.OwnerCurrentUser})
	if err != nil || !has {
		t.Fatalf("HasSegments(live) = (%v, %v), want (true, nil)", has, err)
	}
	var seqs []uint64
	res, err := ReplayReadOnly(dir, ReadOnlyOptions{
		Owner:         fsx.OwnerCurrentUser,
		AllowLiveTail: true,
	}, 3, func(r Record) error {
		seqs = append(seqs, r.Seq)
		return nil
	})
	if err != nil {
		t.Fatalf("ReplayReadOnly(live): %v", err)
	}
	if res.FirstSeq != 1 || res.LastSeq != 6 || res.Replayed != 4 || len(seqs) != 4 {
		t.Fatalf("ReplayResult = %+v seqs=%v", res, seqs)
	}
}

func TestReplayReadOnlyTornTailAndFailClosedCorruption(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "wal")
	w, err := Open(dir, Options{SegmentMaxBytes: 128})
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := w.Append(ctx, []byte("record-payload-abcdefghij"), 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	segs := w.Segments()
	if len(segs) < 2 {
		t.Fatalf("expected >=2 segments, got %d", len(segs))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// Append torn bytes (partial frame header + zero tail) to the tail segment;
	// ReplayReadOnly must stop cleanly without modifying file size on disk.
	tailPath := filepath.Join(dir, segs[len(segs)-1].FileName)
	origBytes, err := os.ReadFile(tailPath)
	if err != nil {
		t.Fatal(err)
	}
	torn := append(append([]byte(nil), origBytes...), make([]byte, 32)...)
	if err := os.WriteFile(tailPath, torn, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := ReplayReadOnly(dir, ReadOnlyOptions{AllowLiveTail: true}, 1, nil)
	if err != nil || res.LastSeq != 5 {
		t.Fatalf("ReplayReadOnly(zero tail) = (%+v, %v), want LastSeq=5", res, err)
	}
	afterInfo, err := os.Stat(tailPath)
	if err != nil || afterInfo.Size() != int64(len(torn)) {
		t.Fatalf("ReplayReadOnly mutated tail size: got %d want %d", afterInfo.Size(), len(torn))
	}

	// Truncated frame payload on tail segment is tolerated read-only.
	partialFrame := appendEncodedFrame(nil, Record{Seq: 6, Flags: 1, BatchCount: 1, Payload: []byte("0123456789abcdef")})
	truncatedTail := append(append([]byte(nil), origBytes...), partialFrame[:len(partialFrame)-5]...)
	if err := os.WriteFile(tailPath, truncatedTail, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err = ReplayReadOnly(dir, ReadOnlyOptions{AllowLiveTail: true}, 1, nil)
	if err != nil || res.LastSeq != 5 {
		t.Fatalf("ReplayReadOnly(truncated tail payload) = (%+v, %v), want LastSeq=5", res, err)
	}

	// Live-tail CRC mismatch at EOF is tolerated when AllowLiveTail=true,
	// but rejected when AllowLiveTail=false.
	corruptLast := append([]byte(nil), partialFrame...)
	corruptLast[len(corruptLast)-1] ^= 0xff
	liveTail := append(append([]byte(nil), origBytes...), corruptLast...)
	if err := os.WriteFile(tailPath, liveTail, 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := ReplayReadOnly(dir, ReadOnlyOptions{AllowLiveTail: true}, 1, nil); err != nil || res.LastSeq != 5 {
		t.Fatalf("ReplayReadOnly(AllowLiveTail=true EOF CRC) = (%+v, %v)", res, err)
	}
	if _, err := ReplayReadOnly(dir, ReadOnlyOptions{AllowLiveTail: false}, 1, nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("ReplayReadOnly(AllowLiveTail=false EOF CRC) = %v, want ErrCorrupt", err)
	}

	// Restore clean tail and corrupt a non-tail segment: MUST fail closed even with AllowLiveTail=true.
	if err := os.WriteFile(tailPath, origBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	firstPath := filepath.Join(dir, segs[0].FileName)
	firstRaw, err := os.ReadFile(firstPath)
	if err != nil {
		t.Fatal(err)
	}
	firstRaw[len(firstRaw)-1] ^= 0xff
	if err := os.WriteFile(firstPath, firstRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReplayReadOnly(dir, ReadOnlyOptions{AllowLiveTail: true}, 1, nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("ReplayReadOnly(corrupt non-tail) = %v, want ErrCorrupt", err)
	}
}

func TestReplayReadOnlyTailPolicy(t *testing.T) {
	header := encodeSegmentHeader(nil)
	frame := appendEncodedFrame(nil, Record{Seq: 1, BatchCount: 1, Payload: []byte("data")})
	for _, tc := range []struct {
		name    string
		segment []byte
		liveOK  bool
	}{
		{"partial_segment", header[:5], true},
		{"partial_frame_header", append(encodeSegmentHeader(nil), frame[:3]...), true},
		{"partial_payload", append(encodeSegmentHeader(nil), frame[:len(frame)-1]...), true},
		{"zero_padding", append(encodeSegmentHeader(nil), make([]byte, frameHeaderBytes+8)...), true},
		{"bad_header_before_data", append(append(encodeSegmentHeader(nil), make([]byte, frameHeaderBytes)...), 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "wal")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, segmentFileName(1)), tc.segment, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := ReplayReadOnly(dir, ReadOnlyOptions{}, 1, nil); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("strict replay: got %v, want ErrCorrupt", err)
			}
			_, err := ReplayReadOnly(dir, ReadOnlyOptions{AllowLiveTail: true}, 1, nil)
			if (tc.liveOK && err != nil) || (!tc.liveOK && !errors.Is(err, ErrCorrupt)) {
				t.Fatalf("live replay: got %v, want success=%v", err, tc.liveOK)
			}
		})
	}
}

func TestReplayReadOnlyBoundsLiveAppend(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "wal")
	w, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	if _, err := w.Append(ctx, []byte("before"), 1, 1); err != nil {
		t.Fatal(err)
	}
	res, err := ReplayReadOnly(dir, ReadOnlyOptions{AllowLiveTail: true}, 1, func(r Record) error {
		if r.Seq != 1 {
			t.Fatalf("replay included concurrent append: %d", r.Seq)
		}
		_, err := w.Append(ctx, []byte("after"), 1, 1)
		return err
	})
	if err != nil || res.Replayed != 1 || res.LastSeq != 1 {
		t.Fatalf("snapshot replay = %+v, %v", res, err)
	}
}
