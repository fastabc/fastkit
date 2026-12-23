package fsx

import (
	"fmt"
	"os"
	"path/filepath"
)

// WriteOptions controls durability guarantees for atomic file writes.
type WriteOptions struct {
	Perm     os.FileMode // defaults to 0o644 when zero
	SyncFile bool        // fsync temporary file before rename (required for fastconf/fastmesh durability)
	SyncDir  bool        // fsync parent directory after rename (required for fastmesh state journals)
}

// WriteResult reports whether os.Rename committed the new file before any
// subsequent error (such as parent directory Sync failure).
type WriteResult struct {
	Renamed bool
}

// StagedFile owns a closed temporary file next to its target destination for
// two-step validation and atomic Commit (or Discard on failure).
type StagedFile struct {
	tmp     string
	path    string
	syncDir bool
}

// WriteFileAtomic writes data to a unique temporary file in path's directory
// and atomically renames it into place without calling fsync. Callers requiring
// crash durability must use WriteFileAtomicWithOptions.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	_, err := WriteFileAtomicWithOptions(path, data, WriteOptions{Perm: perm})
	return err
}

// WriteFileAtomicWithOptions performs an atomic write with explicit file and
// parent-directory fsync control and reports whether rename completed.
func WriteFileAtomicWithOptions(path string, data []byte, opts WriteOptions) (WriteResult, error) {
	staged, err := StageFileAtomic(path, data, opts)
	if err != nil {
		return WriteResult{}, err
	}
	defer staged.Discard()
	return staged.Commit()
}

// StageFileAtomic writes, optionally fsyncs, sets permissions, and closes a
// sibling temporary file without modifying path. Defer Discard immediately and
// call Commit after any caller-side validation succeeds.
func StageFileAtomic(path string, data []byte, opts WriteOptions) (*StagedFile, error) {
	perm := opts.Perm
	if perm == 0 {
		perm = 0o644
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return nil, err
	}
	staged := &StagedFile{
		tmp:     tmp.Name(),
		path:    path,
		syncDir: opts.SyncDir,
	}
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Chmod(perm)
	}
	if err == nil && opts.SyncFile {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		staged.Discard()
		return nil, err
	}
	return staged, nil
}

// TempPath returns the path of the staged temporary file before Commit/Discard.
func (s *StagedFile) TempPath() string {
	if s == nil {
		return ""
	}
	return s.tmp
}

// Commit atomically replaces the destination path with the staged file. If
// SyncDir was enabled and fails after rename succeeds, WriteResult.Renamed is
// true so callers know the new file is already visible on disk. Platforms
// without directory sync return an error wrapping errors.ErrUnsupported.
func (s *StagedFile) Commit() (WriteResult, error) {
	if s == nil || s.tmp == "" {
		return WriteResult{}, os.ErrClosed
	}
	if err := os.Rename(s.tmp, s.path); err != nil {
		return WriteResult{}, fmt.Errorf("fsx: atomic rename %s: %w", s.path, err)
	}
	s.tmp = ""
	if !s.syncDir {
		return WriteResult{Renamed: true}, nil
	}
	if err := syncDir(filepath.Dir(s.path)); err != nil {
		return WriteResult{Renamed: true}, fmt.Errorf("fsx: sync dir %s: %w", filepath.Dir(s.path), err)
	}
	return WriteResult{Renamed: true}, nil
}

// Discard removes an uncommitted temporary file; it is safe after Commit or on nil.
func (s *StagedFile) Discard() {
	if s == nil || s.tmp == "" {
		return
	}
	_ = os.Remove(s.tmp)
	s.tmp = ""
}
