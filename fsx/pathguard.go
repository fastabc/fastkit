package fsx

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fastabc/fastkit/iox"
)

// Roots is an immutable set of canonical allowed directories for path traversal
// protection after resolving symlinks.
type Roots struct{ values []string }

// NewRoots validates and canonicalizes allowedRoots.
func NewRoots(allowedRoots []string) (Roots, error) {
	if len(allowedRoots) == 0 {
		return Roots{}, errors.New("fsx: allowed roots are empty")
	}
	values := make([]string, 0, len(allowedRoots))
	for _, raw := range allowedRoots {
		if !filepath.IsAbs(raw) {
			return Roots{}, fmt.Errorf("fsx: root %q is not absolute", raw)
		}
		root, err := filepath.EvalSymlinks(filepath.Clean(raw))
		if err != nil {
			return Roots{}, fmt.Errorf("fsx: resolve root %q: %w", raw, err)
		}
		info, err := os.Stat(root)
		if err != nil {
			return Roots{}, fmt.Errorf("fsx: stat root %q: %w", raw, err)
		}
		if !info.IsDir() {
			return Roots{}, fmt.Errorf("fsx: root %q is not a directory", raw)
		}
		values = append(values, root)
	}
	return Roots{values: values}, nil
}

// Check resolves path through existing symlinks and returns its canonical
// location when it stays inside one of the allowed roots. A final leaf file
// need not exist; its nearest existing ancestor is resolved first. Device files
// are always rejected.
func (r Roots) Check(path string) (string, error) {
	if len(r.values) == 0 {
		return "", errors.New("fsx: allowed roots are empty")
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("fsx: path %q is not absolute", path)
	}
	clean := filepath.Clean(path)
	resolved, err := resolveExistingAncestor(clean)
	if err != nil {
		return "", fmt.Errorf("fsx: resolve %q: %w", path, err)
	}
	allowed := false
	for _, root := range r.values {
		rel, relErr := filepath.Rel(root, resolved)
		if relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", fmt.Errorf("fsx: path %q is outside configured roots", path)
	}
	if info, statErr := os.Stat(resolved); statErr == nil && info.Mode()&os.ModeDevice != 0 {
		return "", fmt.Errorf("fsx: path %q is a device", path)
	}
	return resolved, nil
}

// OpenRoot validates dir against the configured allowed roots and opens it as
// a symlink-confined *os.Root (Go 1.24+) to prevent TOCTOU escapes.
func (r Roots) OpenRoot(dir string) (*os.Root, error) {
	checked, err := r.Check(dir)
	if err != nil {
		return nil, err
	}
	return os.OpenRoot(checked)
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

	f, err := r.Open(name)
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
