package fsx

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// WriteFileAtomicAt replaces a single basename within an already-open, trusted
// root. It writes a private exclusive sibling temporary file, applies Perm,
// optionally syncs it, closes it, then renames it within that same root. A
// destination symlink is replaced as a directory entry, never followed.
// The caller owns root, its trust/permissions and any inter-writer lock.
// Like WriteFileAtomicWithOptions, Renamed means the commit is already visible
// even if SyncDir subsequently fails; Durable requires both requested syncs.
// Directory sync remains subject to platform/filesystem support.
func WriteFileAtomicAt(root *os.Root, name string, data []byte, opts WriteOptions) (WriteResult, error) {
	return writeFileAtomicAt(root, name, data, opts, SyncRootDir)
}

func writeFileAtomicAt(root *os.Root, name string, data []byte, opts WriteOptions, syncRoot func(*os.Root) error) (WriteResult, error) {
	if root == nil || !cleanLocalPath(name) || name == "." || filepath.Base(name) != name || opts.Perm&^os.ModePerm != 0 {
		return WriteResult{}, fs.ErrInvalid
	}
	perm := opts.Perm
	if perm == 0 {
		perm = 0o644
	}
	// A random basename has a fixed bounded length independent of name.
	tmp, err := randomName(".atomic-")
	if err != nil {
		return WriteResult{}, err
	}
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return WriteResult{}, err
	}
	defer func() {
		if tmp != "" {
			_ = root.Remove(tmp)
		}
	}()
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(perm)
	}
	if err == nil && opts.SyncFile {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return WriteResult{}, err
	}
	if err = root.Rename(tmp, name); err != nil {
		return WriteResult{}, fmt.Errorf("fsx: rooted atomic rename %s: %w", name, err)
	}
	tmp = ""
	if !opts.SyncDir {
		return WriteResult{Renamed: true}, nil
	}
	if err = syncRoot(root); err != nil {
		return WriteResult{Renamed: true}, fmt.Errorf("fsx: sync rooted directory: %w", err)
	}
	return WriteResult{Renamed: true, Durable: opts.SyncFile}, nil
}
