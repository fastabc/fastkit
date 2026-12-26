package wal

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/fastabc/fastkit/fsx"
)

// ReadOnlyOptions configures read-only WAL inspection and replay without
// acquiring an exclusive lock, creating directories, or truncating disk files.
type ReadOnlyOptions struct {
	// MaxRecordBytes bounds one frame payload (default 16 MiB, hard cap 64 MiB).
	MaxRecordBytes int
	// Owner optionally enforces Unix UID ownership on the WAL directory and segments.
	Owner fsx.OwnerPolicy
	// AllowLiveTail tolerates an incomplete, zero-filled, or partially flushed
	// final frame at EOF of the tail segment when a live writer may concurrently
	// append. Non-tail segments and mid-segment corruption always fail closed.
	AllowLiveTail bool
}

// ReplayResult summarizes a completed read-only WAL replay.
type ReplayResult struct {
	Segments int
	FirstSeq uint64
	LastSeq  uint64
	Replayed int
}

type rawWALSeg struct {
	name     string
	firstSeq uint64
}

// HasSegments reports whether dir already contains at least one valid WAL
// segment without creating directories or acquiring locks. A missing directory
// returns (false, nil).
func HasSegments(dir string, opts ReadOnlyOptions) (bool, error) {
	if opts.Owner > fsx.OwnerCurrentUserOrRoot {
		return false, fs.ErrInvalid
	}
	if !filepath.IsAbs(dir) {
		return false, fmt.Errorf("wal: absolute private directory required: %w", fs.ErrInvalid)
	}
	cleaned := filepath.Clean(dir)
	if _, err := os.Lstat(cleaned); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	root, _, err := fsx.OpenPrivateRoot(cleaned, fsx.PrivateRootOptions{
		Create: false,
		Owner:  opts.Owner,
	})
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()

	segs, err := listReadOnlySegments(root, opts.Owner)
	if err != nil {
		return false, err
	}
	return len(segs) > 0, nil
}

// ReplayReadOnly validates and replays records with Seq >= fromSeq from dir
// without taking a directory lock, creating directories, or modifying/truncating
// any segment files. Returns fs.ErrNotExist if dir does not exist.
func ReplayReadOnly(dir string, opts ReadOnlyOptions, fromSeq uint64, fn func(Record) error) (ReplayResult, error) {
	if opts.Owner > fsx.OwnerCurrentUserOrRoot {
		return ReplayResult{}, fs.ErrInvalid
	}
	maxRec := opts.MaxRecordBytes
	if maxRec <= 0 {
		maxRec = defaultMaxRecordBytes
	}
	if maxRec > hardMaxRecordBytes {
		maxRec = hardMaxRecordBytes
	}

	root, _, err := fsx.OpenPrivateRoot(dir, fsx.PrivateRootOptions{
		Create: false,
		Owner:  opts.Owner,
	})
	if err != nil {
		return ReplayResult{}, err
	}
	defer func() { _ = root.Close() }()

	segs, err := listReadOnlySegments(root, opts.Owner)
	if err != nil {
		return ReplayResult{}, err
	}
	var (
		res         ReplayResult
		prevLastSeq uint64
	)
	for i, seg := range segs {
		isTail := i == len(segs)-1
		segFirst, segLast, segCount, replayed, err := replaySegmentReadOnly(
			root, seg, prevLastSeq, fromSeq, maxRec, opts.Owner, isTail, opts.AllowLiveTail, fn,
		)
		if err != nil {
			return ReplayResult{}, err
		}
		if segCount == 0 {
			continue
		}
		res.Segments++
		if res.FirstSeq == 0 {
			res.FirstSeq = segFirst
		}
		res.LastSeq = segLast
		res.Replayed += replayed
		prevLastSeq = segLast
	}
	return res, nil
}

func listReadOnlySegments(root *os.Root, owner fsx.OwnerPolicy) ([]rawWALSeg, error) {
	dirFile, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	entries, readErr := dirFile.ReadDir(-1)
	closeErr := dirFile.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}

	var found []rawWALSeg
	for _, entry := range entries {
		name := entry.Name()
		if !isWALCandidate(name) {
			continue
		}
		firstSeq, ok := parseSegmentFileName(name)
		if !ok {
			return nil, fmt.Errorf("%w: unexpected WAL filename %q", ErrCorrupt, name)
		}
		info, err := root.Lstat(name)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !fsx.IsPrivateFileMode(info.Mode()) || fsx.CheckOwner(info, owner) != nil {
			return nil, fmt.Errorf("%w: unsafe WAL segment %q", ErrCorrupt, name)
		}
		found = append(found, rawWALSeg{name: name, firstSeq: firstSeq})
	}
	slices.SortFunc(found, func(a, b rawWALSeg) int {
		if a.firstSeq < b.firstSeq {
			return -1
		}
		if a.firstSeq > b.firstSeq {
			return 1
		}
		return 0
	})
	return found, nil
}

func replaySegmentReadOnly(
	root *os.Root,
	seg rawWALSeg,
	prevLastSeq, fromSeq uint64,
	maxRec int,
	owner fsx.OwnerPolicy,
	isTail, allowLiveTail bool,
	fn func(Record) error,
) (firstSeq, lastSeq uint64, count, replayed int, err error) {
	f, err := root.Open(seg.name)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if !fsx.IsPrivateFileMode(info.Mode()) || fsx.CheckOwner(info, owner) != nil {
		return 0, 0, 0, 0, fmt.Errorf("%w: unsafe WAL segment %q", ErrCorrupt, seg.name)
	}

	// Freeze this segment at its observed length so a busy writer cannot
	// turn bounded inspection into an unending follow of its active tail.
	br := bufio.NewReaderSize(io.LimitReader(f, info.Size()), walReadBufSize)
	var segHdr [segmentHeaderBytes]byte
	_, hdrErr := io.ReadFull(br, segHdr[:])
	if isTail && allowLiveTail && (errors.Is(hdrErr, io.EOF) || errors.Is(hdrErr, io.ErrUnexpectedEOF)) {
		return 0, 0, 0, 0, nil
	}
	if hdrErr != nil {
		return 0, 0, 0, 0, fmt.Errorf("%w: read segment header %q: %v", ErrCorrupt, seg.name, hdrErr)
	}
	if isTail && allowLiveTail && allZeroBytes(segHdr[:]) && isRemainingAllZero(br) {
		return 0, 0, 0, 0, nil
	}
	if err := validateSegmentHeader(segHdr[:]); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("%w: %s", err, seg.name)
	}

	var frameHdr [frameHeaderBytes]byte
	for {
		_, err := io.ReadFull(br, frameHdr[:])
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if isTail && allowLiveTail && errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			return 0, 0, 0, 0, fmt.Errorf("%w: read frame header in %q: %v", ErrCorrupt, seg.name, err)
		}
		pLen, rec, wantCRC, err := decodeFrameHeader(frameHdr[:], maxRec)
		if err != nil {
			if isTail && allowLiveTail {
				if allZeroBytes(frameHdr[:]) {
					if isRemainingAllZero(br) {
						break
					}
				} else if isReaderAtEOF(br) {
					break
				}
			}
			return 0, 0, 0, 0, fmt.Errorf("%w: in %q", err, seg.name)
		}
		payload := make([]byte, pLen)
		if _, err := io.ReadFull(br, payload); err != nil {
			if isTail && allowLiveTail && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
				break
			}
			return 0, 0, 0, 0, fmt.Errorf("%w: read frame payload in %q: %v", ErrCorrupt, seg.name, err)
		}
		if !verifyFrameCRC(frameHdr[:], payload, wantCRC) {
			// A live writer may have partially populated bytes of the final
			// frame at EOF; mid-segment CRC mismatch always fails closed.
			if isTail && allowLiveTail && isReaderAtEOF(br) {
				break
			}
			return 0, 0, 0, 0, fmt.Errorf("%w: checksum mismatch in %q", ErrCorrupt, seg.name)
		}
		if count == 0 {
			if rec.Seq != seg.firstSeq || rec.Seq <= prevLastSeq {
				return 0, 0, 0, 0, fmt.Errorf("%w: unexpected first seq %d in %q (want %d, prev %d)", ErrCorrupt, rec.Seq, seg.name, seg.firstSeq, prevLastSeq)
			}
			firstSeq = rec.Seq
		} else if rec.Seq <= lastSeq {
			return 0, 0, 0, 0, fmt.Errorf("%w: non-monotonic seq %d after %d in %q", ErrCorrupt, rec.Seq, lastSeq, seg.name)
		}
		lastSeq = rec.Seq
		count++
		if rec.Seq >= fromSeq {
			rec.Payload = payload
			if fn != nil {
				if err := fn(rec); err != nil {
					return 0, 0, 0, 0, err
				}
			}
			replayed++
		}
	}
	if count == 0 && !isTail {
		return 0, 0, 0, 0, fmt.Errorf("%w: non-tail segment %q contains no records", ErrCorrupt, seg.name)
	}
	return firstSeq, lastSeq, count, replayed, nil
}

func isRemainingAllZero(br *bufio.Reader) bool {
	var buf [4096]byte
	for {
		n, err := br.Read(buf[:])
		if n > 0 && !allZeroBytes(buf[:n]) {
			return false
		}
		if err != nil {
			return errors.Is(err, io.EOF)
		}
	}
}

func isReaderAtEOF(br *bufio.Reader) bool {
	_, err := br.ReadByte()
	return errors.Is(err, io.EOF)
}
