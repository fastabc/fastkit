package file

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"

	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/internal/memengine"
	"github.com/fastabc/fastkit/wal"
)

func (s *Store) compactLoop() {
	defer close(s.compactDone)
	for {
		select {
		case <-s.stopCompact:
			return
		case <-s.compactCh:
			if err := s.compactBackground(); err != nil && !errors.Is(err, os.ErrClosed) {
				if s.warn != nil {
					s.warn("background compaction failed", err)
				}
			}
		}
	}
}

func (s *Store) triggerBackgroundCompact() {
	select {
	case s.compactCh <- struct{}{}:
	default:
	}
}

// compactBackground takes a microsecond snapshot under Engine lock and rotates
// the WAL under commitMu (never blocking concurrent reads on disk I/O), then
// encodes, fsyncs, and atomically renames snapshot.json completely lock-free,
// and finally reclaims covered WAL segments via TruncateBefore(cutSeq).
func (s *Store) compactBackground() error {
	s.compactMu.Lock()
	defer s.compactMu.Unlock()

	s.pipeline.commitMu.Lock()
	s.Engine.Lock()
	if s.closed || s.log == nil || s.root == nil {
		s.Engine.Unlock()
		s.pipeline.commitMu.Unlock()
		return os.ErrClosed
	}
	snap := s.Engine.SnapshotLocked()
	s.Engine.Unlock()

	if err := s.log.Rotate(); err != nil {
		s.pipeline.commitMu.Unlock()
		if errors.Is(err, wal.ErrCommitUncertain) {
			s.walUncertain.Store(true)
			return errors.Join(objstore.ErrCommitUncertain, err)
		}
		return err
	}
	cutSeq := s.log.LastSeq() + 1
	opsBefore := s.walOps.Load()
	bytesBefore := s.walBytes.Load()
	s.pipeline.commitMu.Unlock()

	if err := s.writeSnapshotAtomic(snap); err != nil {
		return err
	}
	if _, err := s.log.TruncateBefore(cutSeq); err != nil {
		if errors.Is(err, wal.ErrCommitUncertain) {
			s.walUncertain.Store(true)
			return errors.Join(objstore.ErrCommitUncertain, err)
		}
		return err
	}
	s.subtractWALCounters(opsBefore, bytesBefore)
	s.walUncertain.Store(false)
	return nil
}

func (s *Store) subtractWALCounters(ops, bytes int64) {
	for {
		cur := s.walOps.Load()
		next := max(int64(0), cur-ops)
		if s.walOps.CompareAndSwap(cur, next) {
			break
		}
	}
	for {
		cur := s.walBytes.Load()
		next := max(int64(0), cur-bytes)
		if s.walBytes.CompareAndSwap(cur, next) {
			break
		}
	}
}

func (s *Store) writeSnapshotAtomic(next memengine.Snapshot) error {
	encoded, err := encodeSnapshot(next)
	if err != nil {
		return err
	}
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tmpName := fmt.Sprintf(".%s.tmp-%s", snapshotFileName, hex.EncodeToString(nonce[:]))
	tmp, err := s.root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cleanupTmp := func() { _ = s.root.Remove(tmpName) }

	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return err
	}
	if err := s.syncFile(tmp); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanupTmp()
		return err
	}
	if err := s.root.Rename(tmpName, snapshotFileName); err != nil {
		cleanupTmp()
		return err
	}
	if err := s.syncDir(s.dir); err != nil {
		s.walUncertain.Store(true)
		return errors.Join(objstore.ErrCommitUncertain, err)
	}
	return nil
}
