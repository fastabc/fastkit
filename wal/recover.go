package wal

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/fastabc/fastkit/fsx"
)

const walReadBufSize = 64 << 10

func (l *Log) recoverLocked() error {
	dirFile, err := l.root.Open(".")
	if err != nil {
		return err
	}
	entries, readErr := dirFile.ReadDir(-1)
	closeErr := dirFile.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}

	type rawSeg struct {
		name     string
		firstSeq uint64
	}
	var found []rawSeg
	for _, entry := range entries {
		name := entry.Name()
		if !isWALCandidate(name) {
			continue
		}
		firstSeq, ok := parseSegmentFileName(name)
		if !ok {
			return fmt.Errorf("%w: unexpected WAL filename %q", ErrCorrupt, name)
		}
		info, err := l.root.Lstat(name)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !fsx.IsPrivateFileMode(info.Mode()) {
			return fmt.Errorf("%w: unsafe WAL segment %q", ErrCorrupt, name)
		}
		found = append(found, rawSeg{name: name, firstSeq: firstSeq})
	}
	slices.SortFunc(found, func(a, b rawSeg) int {
		if a.firstSeq < b.firstSeq {
			return -1
		}
		if a.firstSeq > b.firstSeq {
			return 1
		}
		return 0
	})

	var prevLastSeq uint64
	for i, seg := range found {
		isTail := i == len(found)-1
		meta, removedEmpty, err := l.verifySegmentLocked(seg.name, seg.firstSeq, prevLastSeq, isTail)
		if err != nil {
			return err
		}
		if removedEmpty {
			continue
		}
		l.segments = append(l.segments, meta)
		if meta.LastSeq > prevLastSeq {
			prevLastSeq = meta.LastSeq
		}
	}
	l.lastSeq = prevLastSeq
	if prevLastSeq > 0 {
		l.nextSeq = prevLastSeq + 1
	}
	if len(l.segments) > 0 {
		tail := l.segments[len(l.segments)-1]
		f, err := l.root.OpenFile(tail.FileName, os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		if _, err := f.Seek(tail.Size, io.SeekStart); err != nil {
			_ = f.Close()
			return err
		}
		l.activeFile = f
		l.activeSize = tail.Size
		l.dirSynced = true
	}
	return nil
}

func isWALCandidate(name string) bool {
	return len(name) >= 4 && name[len(name)-4:] == ".wal"
}

func (l *Log) verifySegmentLocked(name string, expectedFirstSeq, prevLastSeq uint64, isTail bool) (SegmentMeta, bool, error) {
	flags := os.O_RDONLY
	if isTail {
		flags = os.O_RDWR
	}
	f, err := l.root.OpenFile(name, flags, 0o600)
	if err != nil {
		return SegmentMeta{}, false, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return SegmentMeta{}, false, err
	}
	fileSize := info.Size()
	if fileSize < segmentHeaderBytes {
		if isTail {
			_ = f.Close()
			if err := l.root.Remove(name); err != nil {
				return SegmentMeta{}, false, err
			}
			if l.opts.SyncMode == SyncAlways {
				if err := l.syncDir(l.dir); err != nil {
					return SegmentMeta{}, false, errors.Join(ErrCommitUncertain, err)
				}
			}
			return SegmentMeta{}, true, nil
		}
		if fileSize == 0 {
			return SegmentMeta{}, false, fmt.Errorf("%w: empty non-tail segment %q", ErrCorrupt, name)
		}
		return SegmentMeta{}, false, fmt.Errorf("%w: truncated segment header in %q", ErrCorrupt, name)
	}

	br := bufio.NewReaderSize(f, walReadBufSize)
	var segHdr [segmentHeaderBytes]byte
	if _, err := io.ReadFull(br, segHdr[:]); err != nil {
		return SegmentMeta{}, false, fmt.Errorf("%w: read segment header %q: %v", ErrCorrupt, name, err)
	}
	if err := validateSegmentHeader(segHdr[:]); err != nil {
		return SegmentMeta{}, false, fmt.Errorf("%w: %s", err, name)
	}

	offset := int64(segmentHeaderBytes)
	var (
		frameHdr [frameHeaderBytes]byte
		firstSeq uint64
		lastSeq  uint64
		count    int
		payload  []byte
	)
	for offset < fileSize {
		rem := fileSize - offset
		if rem < frameHeaderBytes {
			if !isTail {
				return SegmentMeta{}, false, fmt.Errorf("%w: truncated frame header in %q at %d", ErrCorrupt, name, offset)
			}
			if err := l.truncateTailLocked(f, offset); err != nil {
				return SegmentMeta{}, false, err
			}
			fileSize = offset
			break
		}
		if _, err := io.ReadFull(br, frameHdr[:]); err != nil {
			return SegmentMeta{}, false, fmt.Errorf("%w: read frame header in %q at %d: %v", ErrCorrupt, name, offset, err)
		}
		pLen, rec, wantCRC, err := decodeFrameHeader(frameHdr[:], l.opts.MaxRecordBytes)
		if err != nil {
			// On filesystems where size extends ahead of data blocks, torn tail
			// regions can be all-zero. Truncate only when every remaining byte
			// from offset to EOF is 0x00; any non-zero corrupt header fails closed.
			if isTail && allZeroBytes(frameHdr[:]) {
				zeroTail, zErr := isAllZeroTail(f, offset, fileSize)
				if zErr != nil {
					return SegmentMeta{}, false, zErr
				}
				if zeroTail {
					if err := l.truncateTailLocked(f, offset); err != nil {
						return SegmentMeta{}, false, err
					}
					fileSize = offset
					break
				}
			}
			return SegmentMeta{}, false, fmt.Errorf("%w: in %q at %d", err, name, offset)
		}
		frameBytes := int64(frameHeaderBytes) + int64(pLen)
		if offset+frameBytes > fileSize {
			if !isTail {
				return SegmentMeta{}, false, fmt.Errorf("%w: truncated frame payload in %q at %d", ErrCorrupt, name, offset)
			}
			if err := l.truncateTailLocked(f, offset); err != nil {
				return SegmentMeta{}, false, err
			}
			fileSize = offset
			break
		}
		if cap(payload) < int(pLen) {
			payload = make([]byte, pLen)
		} else {
			payload = payload[:pLen]
		}
		if _, err := io.ReadFull(br, payload); err != nil {
			return SegmentMeta{}, false, fmt.Errorf("%w: read frame payload in %q at %d: %v", ErrCorrupt, name, offset, err)
		}
		if !verifyFrameCRC(frameHdr[:], payload, wantCRC) {
			return SegmentMeta{}, false, fmt.Errorf("%w: checksum mismatch in %q at %d", ErrCorrupt, name, offset)
		}
		if count == 0 {
			if rec.Seq != expectedFirstSeq || rec.Seq <= prevLastSeq {
				return SegmentMeta{}, false, fmt.Errorf("%w: unexpected first seq %d in %q (want %d, prev %d)", ErrCorrupt, rec.Seq, name, expectedFirstSeq, prevLastSeq)
			}
			firstSeq = rec.Seq
		} else if rec.Seq <= lastSeq {
			return SegmentMeta{}, false, fmt.Errorf("%w: non-monotonic seq %d after %d in %q", ErrCorrupt, rec.Seq, lastSeq, name)
		}
		lastSeq = rec.Seq
		count++
		offset += frameBytes
	}

	if count == 0 {
		if isTail {
			_ = f.Close()
			if err := l.root.Remove(name); err != nil {
				return SegmentMeta{}, false, err
			}
			if l.opts.SyncMode == SyncAlways {
				if err := l.syncDir(l.dir); err != nil {
					return SegmentMeta{}, false, errors.Join(ErrCommitUncertain, err)
				}
			}
			return SegmentMeta{}, true, nil
		}
		return SegmentMeta{}, false, fmt.Errorf("%w: non-tail segment %q contains no records", ErrCorrupt, name)
	}
	return SegmentMeta{
		FileName: name,
		FirstSeq: firstSeq,
		LastSeq:  lastSeq,
		Size:     fileSize,
		Records:  count,
	}, false, nil
}

func allZeroBytes(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func isAllZeroTail(f *os.File, fromOffset, fileSize int64) (bool, error) {
	if _, err := f.Seek(fromOffset, io.SeekStart); err != nil {
		return false, err
	}
	var buf [4096]byte
	rem := fileSize - fromOffset
	for rem > 0 {
		n, err := f.Read(buf[:min(rem, int64(len(buf)))])
		if n > 0 {
			if !allZeroBytes(buf[:n]) {
				return false, nil
			}
			rem -= int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return false, err
		}
	}
	return rem == 0, nil
}

func (l *Log) truncateTailLocked(f *os.File, offset int64) error {
	if err := f.Truncate(offset); err != nil {
		return err
	}
	if l.opts.SyncMode == SyncAlways {
		return l.syncF(f)
	}
	return nil
}

func (l *Log) replaySegment(seg SegmentMeta, fromSeq uint64, fn func(Record) error) error {
	f, err := l.root.Open(seg.FileName)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	if _, err := f.Seek(segmentHeaderBytes, io.SeekStart); err != nil {
		return err
	}
	br := bufio.NewReaderSize(io.LimitReader(f, seg.Size-segmentHeaderBytes), walReadBufSize)
	offset := int64(segmentHeaderBytes)
	var (
		frameHdr [frameHeaderBytes]byte
		scratch  []byte
	)
	for offset < seg.Size {
		if _, err := io.ReadFull(br, frameHdr[:]); err != nil {
			return fmt.Errorf("%w: replay header %q at %d: %v", ErrCorrupt, seg.FileName, offset, err)
		}
		pLen, rec, wantCRC, err := decodeFrameHeader(frameHdr[:], l.opts.MaxRecordBytes)
		if err != nil {
			return err
		}
		offset += int64(frameHeaderBytes) + int64(pLen)
		if rec.Seq < fromSeq {
			if cap(scratch) < int(pLen) {
				scratch = make([]byte, pLen)
			} else {
				scratch = scratch[:pLen]
			}
			if _, err := io.ReadFull(br, scratch); err != nil {
				return fmt.Errorf("%w: replay payload %q at %d: %v", ErrCorrupt, seg.FileName, offset, err)
			}
			if !verifyFrameCRC(frameHdr[:], scratch, wantCRC) {
				return fmt.Errorf("%w: replay checksum mismatch in %q at %d", ErrCorrupt, seg.FileName, offset)
			}
			continue
		}
		payload := make([]byte, pLen)
		if _, err := io.ReadFull(br, payload); err != nil {
			return fmt.Errorf("%w: replay payload %q at %d: %v", ErrCorrupt, seg.FileName, offset, err)
		}
		if !verifyFrameCRC(frameHdr[:], payload, wantCRC) {
			return fmt.Errorf("%w: replay checksum mismatch in %q at %d", ErrCorrupt, seg.FileName, offset)
		}
		rec.Payload = payload
		if err := fn(rec); err != nil {
			return err
		}
	}
	return nil
}
