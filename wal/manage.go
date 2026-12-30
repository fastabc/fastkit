package wal

import (
	"errors"
	"io/fs"
	"slices"
)

// Replay streams committed records with Seq >= fromSeq in ascending order.
// The segment set and tail sizes are fixed at entry. Each callback receives an
// owned payload and may call LastSeq, Stats or Segments. Do not recursively
// Replay, write to, or close this log from fn. Reset, prune and Close wait for
// the stream; ordinary appends and rotation can continue while it is read.
func (l *Log) Replay(fromSeq uint64, fn func(Record) error) error {
	if fn == nil {
		return errors.New("wal: replay callback required")
	}
	if l == nil {
		return ErrClosed
	}
	l.viewMu.RLock()
	defer l.viewMu.RUnlock()
	if err := l.lockIO(); err != nil {
		return err
	}
	segments := slices.Clone(l.segments)
	l.ioMu.Unlock()
	for _, seg := range segments {
		if seg.LastSeq < fromSeq {
			continue
		}
		if err := l.replaySegment(seg, fromSeq, fn); err != nil {
			return err
		}
	}
	return nil
}

// Sync explicitly flushes the active segment file and pending directory metadata
// to durable storage (useful with SyncNone or before external checkpoints).
// A first explicit Sync also establishes reachability of the WAL directory.
func (l *Log) Sync() error {
	if err := l.lockIO(); err != nil {
		return err
	}
	defer l.ioMu.Unlock()

	if l.activeFile != nil {
		l.syncCalls.Add(1)
		if err := l.syncF(l.activeFile); err != nil {
			return err
		}
	}
	if !l.dirSynced {
		if err := l.syncDir(l.dir); err != nil {
			return errors.Join(ErrCommitUncertain, err)
		}
		l.dirSynced = true
	}
	if err := l.syncOpenPath(); err != nil {
		return errors.Join(ErrCommitUncertain, err)
	}
	return nil
}

// Rotate seals the current non-empty active segment (invoking OnSegmentSealed
// when configured) so subsequent TruncateBefore calls can reclaim it after a
// checkpoint without waiting for SegmentMaxBytes. Safe to call when idle or
// already rotated (no-op).
func (l *Log) Rotate() error {
	if err := l.lockIO(); err != nil {
		return err
	}
	if l.activeFile == nil || l.activeSize <= segmentHeaderBytes {
		l.ioMu.Unlock()
		return nil
	}
	if !l.dirSynced && l.opts.SyncMode == SyncAlways {
		if syncErr := l.syncDir(l.dir); syncErr != nil {
			l.ioMu.Unlock()
			return errors.Join(ErrCommitUncertain, syncErr)
		}
		l.dirSynced = true
	}
	sealed, hasSealed, err := l.sealActiveLocked()
	l.ioMu.Unlock()
	if err != nil {
		return err
	}
	if hasSealed && l.opts.OnSegmentSealed != nil {
		return l.opts.OnSegmentSealed(sealed)
	}
	return nil
}

// TruncateBefore deletes sealed segments whose LastSeq < minKeepSeq and syncs
// the directory. An open active tail segment is never removed until sealed via
// SegmentMaxBytes rotation or Rotate().
func (l *Log) TruncateBefore(minKeepSeq uint64) (int, error) {
	if l == nil {
		return 0, ErrClosed
	}
	l.viewMu.Lock()
	defer l.viewMu.Unlock()
	if err := l.lockIO(); err != nil {
		return 0, err
	}
	defer l.ioMu.Unlock()

	limit := len(l.segments)
	if l.activeFile != nil {
		limit-- // keep the currently open active tail segment
	}
	if limit <= 0 {
		return 0, nil
	}
	removed := 0
	for removed < limit && l.segments[removed].LastSeq < minKeepSeq {
		if err := l.root.Remove(l.segments[removed].FileName); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removed, err
		}
		removed++
	}
	if removed == 0 {
		return 0, nil
	}
	l.segments = append(l.segments[:0], l.segments[removed:]...)
	if l.opts.SyncMode == SyncAlways {
		if err := l.syncDir(l.dir); err != nil {
			return removed, errors.Join(ErrCommitUncertain, err)
		}
	}
	return removed, nil
}

// Reset removes all segments and starts future appends at nextSeq (or
// LastSeq+1 when nextSeq == 0). Call only after a durable checkpoint snapshot
// covers all prior WAL records.
func (l *Log) Reset(nextSeq uint64) error {
	if l == nil {
		return ErrClosed
	}
	l.viewMu.Lock()
	defer l.viewMu.Unlock()
	if err := l.lockIO(); err != nil {
		return err
	}
	defer l.ioMu.Unlock()

	var errs []error
	if l.activeFile != nil {
		if err := l.activeFile.Close(); err != nil {
			errs = append(errs, err)
		}
		l.activeFile = nil
		l.activeSize = 0
	}
	for _, seg := range l.segments {
		if err := l.root.Remove(seg.FileName); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	l.segments = nil
	l.dirSynced = false
	if nextSeq > 0 {
		l.nextSeq = nextSeq
		if nextSeq > 1 {
			l.lastSeq = nextSeq - 1
		} else {
			l.lastSeq = 0
		}
	} else {
		l.nextSeq = l.lastSeq + 1
	}
	l.lastSeqAtomic.Store(l.lastSeq)
	if l.opts.SyncMode == SyncAlways {
		if err := l.syncDir(l.dir); err != nil {
			errs = append(errs, errors.Join(ErrCommitUncertain, err))
		}
	}
	return errors.Join(errs...)
}
