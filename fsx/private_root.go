package fsx

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// PrivateRootOptions controls OpenPrivateRoot behavior.
type PrivateRootOptions struct {
	// Create creates the directory with mode 0700 (on Unix) if it does not exist.
	Create bool
	// Owner optionally enforces Unix UID ownership on the private directory.
	Owner OwnerPolicy
}

// IsPrivateDirMode reports whether mode represents an owner-only directory
// (0700 on Unix; any directory on non-Unix where ACLs are operator-managed).
func IsPrivateDirMode(mode os.FileMode) bool {
	return privateDirModeOK(mode)
}

// IsPrivateFileMode reports whether mode represents an owner-only regular file
// (0600 on Unix; any regular file on non-Unix where ACLs are operator-managed).
func IsPrivateFileMode(mode os.FileMode) bool {
	return privateFileModeOK(mode)
}

// OpenPrivateRoot validates and pins a private, non-symlink directory as an
// *os.Root alongside its resolved canonical path. On Unix the leaf directory
// must have exact mode 0700. Callers own the returned *os.Root and must close it.
func OpenPrivateRoot(dir string, opts PrivateRootOptions) (*os.Root, string, error) {
	if opts.Owner > OwnerCurrentUserOrRoot {
		return nil, "", fmt.Errorf("fsx: invalid owner policy: %w", fs.ErrInvalid)
	}
	if !filepath.IsAbs(dir) {
		return nil, "", fmt.Errorf("fsx: absolute private directory required: %w", fs.ErrInvalid)
	}
	cleaned := filepath.Clean(dir)
	if cleaned == filepath.Dir(cleaned) {
		return nil, "", fmt.Errorf("fsx: filesystem root cannot be used as private directory: %w", fs.ErrInvalid)
	}
	if opts.Create {
		if err := os.MkdirAll(cleaned, 0o700); err != nil {
			return nil, "", err
		}
	}
	st, err := os.Lstat(cleaned)
	if err != nil {
		return nil, "", err
	}
	if st.Mode()&os.ModeSymlink != 0 || !privateDirModeOK(st.Mode()) {
		return nil, "", fmt.Errorf("fsx: directory must not be a symlink and must have mode 0700: %w", fs.ErrPermission)
	}
	if err := CheckOwner(st, opts.Owner); err != nil {
		return nil, "", fmt.Errorf("fsx: directory ownership mismatch: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(directoryPath(resolved))
	if err != nil {
		return nil, "", err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(st, opened) || !privateDirModeOK(opened.Mode()) || CheckOwner(opened, opts.Owner) != nil {
		_ = root.Close()
		return nil, "", fmt.Errorf("fsx: private directory changed during open: %w", fs.ErrPermission)
	}
	return root, resolved, nil
}
