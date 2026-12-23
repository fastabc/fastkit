package fsx

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/fastabc/fastkit/iox"
)

// Roots is an immutable set of canonical allowed directories for path traversal
// protection after resolving symlinks.
type Roots struct{ values []allowedRoot }

type allowedRoot struct {
	path string
	info os.FileInfo
}

// NewRoots validates and canonicalizes allowedRoots.
func NewRoots(allowedRoots []string) (Roots, error) {
	if len(allowedRoots) == 0 {
		return Roots{}, errors.New("fsx: allowed roots are empty")
	}
	values := make([]allowedRoot, 0, len(allowedRoots))
	for _, raw := range allowedRoots {
		if !filepath.IsAbs(raw) {
			return Roots{}, fmt.Errorf("fsx: root %q is not absolute", raw)
		}
		root, err := filepath.EvalSymlinks(filepath.Clean(raw))
		if err != nil {
			return Roots{}, fmt.Errorf("fsx: resolve root %q: %w", raw, err)
		}
		// Capture the ID from a handle. On Windows os.Stat can defer the ID
		// lookup until SameFile, when the path may name a different directory.
		f, err := os.OpenFile(root, os.O_RDONLY|nonblock, 0)
		if err != nil {
			return Roots{}, fmt.Errorf("fsx: open root %q: %w", raw, err)
		}
		info, err := f.Stat()
		_ = f.Close()
		if err != nil {
			return Roots{}, fmt.Errorf("fsx: stat root %q: %w", raw, err)
		}
		if !info.IsDir() {
			return Roots{}, fmt.Errorf("fsx: root %q is not a directory", raw)
		}
		values = append(values, allowedRoot{root, info})
	}
	return Roots{values: values}, nil
}

// Check resolves path through existing symlinks and returns its canonical
// location when it stays inside one of the allowed roots. A final leaf file
// need not exist; its nearest existing ancestor is resolved first. Device files
// are always rejected.
func (r Roots) Check(path string) (string, error) {
	root, rel, err := r.resolve(path)
	if err != nil {
		return "", err
	}
	return filepath.Join(root.path, rel), nil
}

func (r Roots) resolve(path string) (allowedRoot, string, error) {
	if len(r.values) == 0 {
		return allowedRoot{}, "", errors.New("fsx: allowed roots are empty")
	}
	if !filepath.IsAbs(path) {
		return allowedRoot{}, "", fmt.Errorf("fsx: path %q is not absolute", path)
	}
	resolved, err := resolveExistingAncestor(filepath.Clean(path))
	if err != nil {
		return allowedRoot{}, "", fmt.Errorf("fsx: resolve %q: %w", path, err)
	}
	for _, root := range r.values {
		rel, err := filepath.Rel(root.path, resolved)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		if info, err := os.Stat(resolved); err == nil && info.Mode()&os.ModeDevice != 0 {
			return allowedRoot{}, "", fmt.Errorf("fsx: path %q is a device", path)
		}
		return root, rel, nil
	}
	return allowedRoot{}, "", fmt.Errorf("fsx: path %q is outside configured roots", path)
}

// OpenRoot opens dir relative to the verified allowed directory. Callers
// must close the returned root. Recreate Roots if a configured root changes.
func (r Roots) OpenRoot(dir string) (*os.Root, error) {
	root, rel, err := r.resolve(dir)
	if err != nil {
		return nil, err
	}
	base, err := os.OpenRoot(root.path)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	info, err := base.Stat(".")
	if err != nil {
		return nil, err
	}
	if !os.SameFile(root.info, info) {
		return nil, fmt.Errorf("fsx: allowed root %q changed", root.path)
	}
	return base.OpenRoot(rel)
}

// ReadFileWithin reads a regular file strictly confined inside root using
// os.OpenRoot and bounded to maxBytes via iox.ReadAllMax. Directories, FIFOs,
// and device files are rejected.
func ReadFileWithin(root, name string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, iox.ErrInvalidLimit
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()

	f, err := r.OpenFile(name, os.O_RDONLY|nonblock, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("fsx: %q is not a regular file", name)
	}
	return iox.ReadAllMax(f, maxBytes)
}

func resolveExistingAncestor(path string) (string, error) {
	current := path
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		suffix = append(suffix, filepath.Base(current))
		current = parent
	}
}
