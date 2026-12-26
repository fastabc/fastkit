package fsx

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/fastabc/fastkit/iox"
)

// PermissionPolicy selects the required Unix mode of a protected input. It
// does not infer the owner or validate ACLs: callers must establish a trusted
// directory and, on non-Unix platforms, equivalent filesystem ACLs.
type PermissionPolicy uint8

const (
	// OperatorManaged permits owner writes and public/group reads, but no
	// group/world writes. It is also used for trusted directory components.
	OperatorManaged PermissionPolicy = iota
	// OwnerOnly permits 0400 or 0600 (for opaque credentials).
	OwnerOnly
	// GroupReadable permits 0400, 0600, 0440 or 0640 (e.g. private keys read
	// by a service group).
	GroupReadable
)

// PermissionsAllow checks the policy's permissions independently of file type.
// Type, identity, ownership and ACL policies must be enforced separately.
func PermissionsAllow(mode os.FileMode, policy PermissionPolicy) bool {
	return policy <= GroupReadable && platformPermissionsAllow(mode, policy)
}

// ReadPolicy bounds a regular-file read. The zero-value permission policy is
// OperatorManaged and the zero-value Owner policy is OwnerAny. Zero MaxBytes
// permits only an empty file.
//
// When Owner is set (non-OwnerAny), the target file must satisfy policy.Owner
// on Unix, and its checked parent directory must be owned by the current user
// or root (OwnerCurrentUserOrRoot) so operator-managed system directories such
// as /etc or /run remain valid while rejecting untrusted third-party owners.
type ReadPolicy struct {
	MaxBytes        int64
	Permissions     PermissionPolicy
	Owner           OwnerPolicy
	RequireNonEmpty bool
}

// ReadRegularAt reads an ordinary file within a previously pinned, trusted
// root. It rejects observed symlinks (including directory components), FIFOs,
// devices, directories, unsafe modes and changes of file identity. On Unix it
// opens nonblocking to avoid a FIFO substitution hanging before f.Stat.
//
// The root's directory, descendant directories and file owners must be under
// trusted operator control. Use a separately pinned generation directory for
// intentional versioned symlinks. Hard links, concurrent trusted in-place
// writes and platform ACLs are not authorized/serialized by this helper.
// Readers needing a consistent generation should use immutable files.
func ReadRegularAt(root *os.Root, name string, policy ReadPolicy) ([]byte, error) {
	if root == nil || !cleanLocalPath(name) || name == "." ||
		policy.Permissions > GroupReadable || policy.Owner > OwnerCurrentUserOrRoot {
		return nil, fs.ErrInvalid
	}
	if policy.MaxBytes < 0 {
		return nil, iox.ErrInvalidLimit
	}
	dir, err := openDirectoryAt(root, filepath.Dir(name), false, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	dirOwner := parentDirOwnerPolicy(policy.Owner)
	if dirInfo, err := dir.Stat("."); err != nil {
		return nil, err
	} else if !trustedDirectoryWithOwner(dirInfo, dirOwner) {
		return nil, fs.ErrPermission
	}
	base := filepath.Base(name)
	check := func(info os.FileInfo) bool {
		return info.Mode().IsRegular() &&
			PermissionsAllow(info.Mode(), policy.Permissions) &&
			CheckOwner(info, policy.Owner) == nil
	}
	before, err := dir.Lstat(base)
	if err != nil {
		return nil, err
	}
	if !check(before) {
		return nil, fs.ErrPermission
	}
	f, err := dir.OpenFile(base, os.O_RDONLY|nonblock, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	actual, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, actual) || !check(actual) {
		return nil, fs.ErrPermission
	}
	if actual.Size() > policy.MaxBytes {
		return nil, iox.ErrLimitExceeded
	}
	if policy.RequireNonEmpty && actual.Size() == 0 {
		return nil, fs.ErrInvalid
	}
	data, err := iox.ReadAllMax(f, policy.MaxBytes)
	if err != nil {
		return nil, err
	}
	// The open handle protects against redirection. Check both its final
	// mode and the name again: do not return a replaced or chmod'd file.
	still, err := f.Stat()
	if err == nil {
		after, e := dir.Lstat(base)
		if e != nil {
			err = e
		} else if !check(still) || !check(after) || !os.SameFile(actual, still) || !os.SameFile(actual, after) ||
			still.Size() != actual.Size() || !still.ModTime().Equal(actual.ModTime()) {
			err = fs.ErrPermission
		}
	}
	if err == nil {
		dirInfo, e := dir.Stat(".")
		if e != nil {
			err = e
		} else if !trustedDirectoryWithOwner(dirInfo, dirOwner) {
			err = fs.ErrPermission
		}
	}
	if err == nil && policy.RequireNonEmpty && len(data) == 0 {
		err = fs.ErrInvalid
	}
	if err != nil {
		clear(data)
		return nil, err
	}
	return data, nil
}

// ReadProtectedFile reads an absolute clean path. Its immediate parent must
// be a trusted non-symlink directory; ancestor paths must be trusted as well.
// Use ReadRegularAt when the caller already owns a pinned root.
func ReadProtectedFile(path string, policy ReadPolicy) ([]byte, error) {
	if !filepath.IsAbs(path) || path != filepath.Clean(path) || path == filepath.Dir(path) ||
		policy.Permissions > GroupReadable || policy.Owner > OwnerCurrentUserOrRoot {
		return nil, fs.ErrInvalid
	}
	dirOwner := parentDirOwnerPolicy(policy.Owner)
	parent := filepath.Dir(path)
	before, err := os.Lstat(parent)
	if err != nil {
		return nil, err
	}
	if !trustedDirectoryWithOwner(before, dirOwner) {
		return nil, fs.ErrPermission
	}
	root, err := os.OpenRoot(directoryPath(parent))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	got, err := root.Stat(".")
	if err != nil {
		return nil, err
	}
	after, err := os.Lstat(parent)
	if err != nil {
		return nil, err
	}
	if !trustedDirectoryWithOwner(got, dirOwner) || !trustedDirectoryWithOwner(after, dirOwner) ||
		!os.SameFile(before, got) || !os.SameFile(got, after) {
		return nil, fs.ErrPermission
	}
	return ReadRegularAt(root, filepath.Base(path), policy)
}

func parentDirOwnerPolicy(fileOwner OwnerPolicy) OwnerPolicy {
	if fileOwner == OwnerAny {
		return OwnerAny
	}
	return OwnerCurrentUserOrRoot
}

func trustedDirectoryWithOwner(info os.FileInfo, owner OwnerPolicy) bool {
	return trustedDirectory(info) && CheckOwner(info, owner) == nil
}

func cleanLocalPath(name string) bool {
	return filepath.IsLocal(name) && filepath.Clean(name) == name
}

func trustedDirectory(info os.FileInfo) bool {
	return info.IsDir() && PermissionsAllow(info.Mode(), OperatorManaged)
}

// Append a literal final dot (do not filepath.Join, which removes it). Unix
// root traversal then opens the previous component as a directory, rather than
// accidentally blocking on a FIFO substituted just before OpenRoot.
func directoryPath(name string) string {
	if name == "" || name == "." {
		return name
	}
	if !os.IsPathSeparator(name[len(name)-1]) {
		name += string(os.PathSeparator)
	}
	return name + "."
}

// openDirectoryAt checks each component's type, permissions and identity,
// pinning the next directory before moving on. The caller owns the result.
// If create is true, only absent components under the already pinned parent
// are created. No symlink is intentionally traversed.
func openDirectoryAt(root *os.Root, rel string, create bool, perm os.FileMode) (*os.Root, error) {
	if root == nil || !cleanLocalPath(rel) || create && (!PermissionsAllow(perm, OperatorManaged) || perm&^os.ModePerm != 0) {
		return nil, fs.ErrInvalid
	}
	cur, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = cur.Close()
		}
	}()
	info, err := cur.Stat(".")
	if err != nil {
		return nil, err
	}
	if !trustedDirectory(info) {
		return nil, fs.ErrPermission
	}
	if rel != "." {
		for _, part := range strings.Split(rel, string(os.PathSeparator)) {
			before, err := cur.Lstat(part)
			if create && errors.Is(err, fs.ErrNotExist) {
				if err = cur.Mkdir(part, perm); err != nil && !errors.Is(err, fs.ErrExist) {
					return nil, err
				}
				before, err = cur.Lstat(part)
			}
			if err != nil {
				return nil, err
			}
			if !trustedDirectory(before) {
				return nil, fs.ErrPermission
			}
			child, err := cur.OpenRoot(directoryPath(part))
			if err != nil {
				return nil, err
			}
			opened, err := child.Stat(".")
			if err != nil {
				_ = child.Close()
				return nil, err
			}
			after, err := cur.Lstat(part)
			if err != nil || !trustedDirectory(opened) || !trustedDirectory(after) ||
				!os.SameFile(before, opened) || !os.SameFile(opened, after) {
				_ = child.Close()
				if err != nil {
					return nil, err
				}
				return nil, fs.ErrPermission
			}
			_ = cur.Close()
			cur = child
		}
	}
	keep = true
	return cur, nil
}
