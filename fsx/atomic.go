package fsx

import (
	"fmt"
	"os"
	"path/filepath"
)

// WriteOptions controls durability guarantees for atomic file writes.
type WriteOptions struct {
	Perm     os.FileMode // defaults to 0o644 when zero
	SyncFile bool        // fsync temporary file before rename
	SyncDir  bool        // fsync parent directory after rename
}

// WriteResult reports whether os.Rename committed the new file before any
// subsequent error (such as parent directory Sync failure) and whether
// full file+directory durability was confirmed.
type WriteResult struct {
	Renamed bool
	Durable bool
}

// StagedFile owns a closed temporary file next to its target destination for
// two-step validation and Commit (or Discard on failure). The caller must
// serialize access and keep the parent path trusted and stable.
type StagedFile struct {
	tmp      string
	path     string
	syncFile bool
	syncDir  bool
}

// WriteFileAtomic writes data to a unique temporary file in path's directory
// and renames it into place without calling fsync. Same-directory rename is
// atomic on Unix; other systems provide their native rename guarantees.
// Callers requiring crash durability must use WriteFileAtomicWithOptions.
// This path-based helper assumes trusted parent directories; use the rooted
// generation helpers for untrusted relative names.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	_, err := WriteFileAtomicWithOptions(path, data, WriteOptions{Perm: perm})
	return err
}

// WriteFileAtomicWithOptions uses the same rename semantics as WriteFileAtomic,
// with explicit file and parent-directory fsync controls. It reports whether
// rename completed even when a subsequent directory sync fails.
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
// call Commit after any caller-side validation succeeds. Do not change the
// working directory during the lifecycle of a staged relative path.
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
		tmp:      tmp.Name(),
		path:     path,
		syncFile: opts.SyncFile,
		syncDir:  opts.SyncDir,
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

// Commit renames the staged file over the destination with WriteFileAtomic's
// platform-specific rename semantics. If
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
		return WriteResult{Renamed: true, Durable: false}, fmt.Errorf("fsx: sync dir %s: %w", filepath.Dir(s.path), err)
	}
	return WriteResult{Renamed: true, Durable: s.syncFile}, nil
}

// Discard removes an uncommitted temporary file; it is safe after Commit or on nil.
func (s *StagedFile) Discard() {
	if s == nil || s.tmp == "" {
		return
	}
	_ = os.Remove(s.tmp)
	s.tmp = ""
}
