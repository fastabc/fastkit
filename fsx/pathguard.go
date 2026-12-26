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
	path     string
	original string
	info     os.FileInfo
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
		values = append(values, allowedRoot{path: root, original: filepath.Clean(raw), info: info})
	}
	return Roots{values: values}, nil
}

// Check resolves path through existing symlinks and returns its canonical
// location when it stays inside one of the allowed roots. A final leaf file
// need not exist; its nearest existing ancestor is resolved first. Device files
// are always rejected. This pathname preflight does not pin an inode; use
// OpenRoot or OpenOrCreateDir for descriptor-confined subsequent I/O.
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
	base, err := root.open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = base.Close() }()
	return base.OpenRoot(directoryPath(rel))
}

func (root allowedRoot) open() (*os.Root, error) {
	base, err := os.OpenRoot(directoryPath(root.path))
	if err != nil {
		return nil, err
	}
	info, err := base.Stat(".")
	if err != nil {
		_ = base.Close()
		return nil, err
	}
	if !os.SameFile(root.info, info) {
		_ = base.Close()
		return nil, fmt.Errorf("fsx: allowed root %q changed", root.path)
	}
	return base, nil
}

// ReadFile reads a bounded regular file at an absolute path under a configured
// root. Replacing the root requires a new Roots. In-root symlinks are supported;
// permissions and ownership are not checked. Use ReadRegularAt for protected files.
func (r Roots) ReadFile(path string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, iox.ErrInvalidLimit
	}
	root, rel, err := r.resolve(path)
	if err != nil {
		return nil, err
	}
	base, err := root.open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = base.Close() }()
	return readFileAt(base, rel, maxBytes)
}

// OpenOrCreateDir pins an existing configured root and creates missing
// directory components below it, without creating paths outside the allowed
// roots. Descendants must be actual operator-managed directories, not links.
// Existing Roots.OpenRoot retains its intentional in-root symlink behavior.
// Callers own the returned root and must close it. This does not provide
// filesystem crash durability; sync directory creation when required.
func (r Roots) OpenOrCreateDir(path string, perm os.FileMode) (*os.Root, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || perm == 0 || perm&^os.ModePerm != 0 || !PermissionsAllow(perm, OperatorManaged) {
		return nil, os.ErrInvalid
	}
	for _, allowed := range r.values {
		// The configured spelling may include a trusted system alias, such
		// as /var on macOS. Pin the originally resolved root; do not resolve
		// arbitrary descendants when creating them.
		for _, basePath := range []string{allowed.original, allowed.path} {
			rel, err := filepath.Rel(basePath, path)
			if err != nil || !filepath.IsLocal(rel) {
				continue
			}
			resolved, err := filepath.EvalSymlinks(basePath)
			if err != nil || resolved != allowed.path {
				return nil, os.ErrPermission
			}
			base, err := os.OpenRoot(directoryPath(allowed.path))
			if err != nil {
				return nil, err
			}
			info, err := base.Stat(".")
			if err != nil || !os.SameFile(allowed.info, info) || !trustedDirectory(info) {
				_ = base.Close()
				return nil, os.ErrPermission
			}
			result, err := openDirectoryAt(base, rel, true, perm)
			_ = base.Close()
			return result, err
		}
	}
	return nil, os.ErrPermission
}

// ReadFileWithin reads a regular file strictly confined inside root using
// os.OpenRoot and bounded to maxBytes via iox.ReadAllMax. The root must name
// an actual directory; directories, FIFOs and device files are rejected as
// requested file contents. In-root symlinks may be followed; for observed
// no-symlink and protected-permission checks, use ReadRegularAt instead.
func ReadFileWithin(root, name string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, iox.ErrInvalidLimit
	}
	r, err := os.OpenRoot(directoryPath(root))
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return readFileAt(r, name, maxBytes)
}

func readFileAt(r *os.Root, name string, maxBytes int64) ([]byte, error) {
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
