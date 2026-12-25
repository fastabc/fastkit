package fsx

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrLinkConflict reports an unexpected active symlink or an immutable
// generation whose files do not match the proposed content.
var ErrLinkConflict = errors.New("fsx: immutable generation or active link conflict")

// StagedFileSpec is one named regular file in an immutable generation. Name
// must be a basename and Perm must specify its exact permissions (on Unix).
type StagedFileSpec struct {
	Name string
	Data []byte
	Perm os.FileMode
}

// StageDir prepares a complete, fsynced generation at target without
// changing any active link. Target is a clean relative directory path; its
// parent must already exist (callers own ancestor-directory durability).
// An identical existing generation is verified and synced again, not
// overwritten. No symlinks are intentionally traversed.
//
// Hold a lock on the same pinned root (AcquireDirLockAt) throughout the
// caller's stage/promote/prune transaction. The root must be trusted and
// other writers must follow the same lock protocol. Rename and directory
// synchronization are subject to platform/filesystem support. If directory rename
// succeeds but sync fails, the target may already exist; retry StageDir with
// the identical files. Stage-only failure does not change an active link.
func StageDir(root *os.Root, target string, files []StagedFileSpec) error {
	if root == nil || !cleanLocalPath(target) || target == "." || len(files) == 0 {
		return fs.ErrInvalid
	}
	names := make(map[string]struct{}, len(files))
	for _, f := range files {
		if !cleanLocalPath(f.Name) || f.Name == "." || filepath.Base(f.Name) != f.Name ||
			f.Perm == 0 || f.Perm&^os.ModePerm != 0 || !PermissionsAllow(f.Perm, OperatorManaged) {
			return fs.ErrInvalid
		}
		if _, ok := names[f.Name]; ok {
			return fs.ErrInvalid
		}
		names[f.Name] = struct{}{}
	}
	parent, err := openDirectoryAt(root, filepath.Dir(target), false, 0)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	name := filepath.Base(target)
	if _, err := parent.Lstat(name); err == nil {
		if err := verifyStagedDir(parent, name, files); err != nil {
			return err
		}
		return syncRootDirectory(parent)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	nonce, err := randomName(".stage-")
	if err != nil {
		return err
	}
	if err := parent.Mkdir(nonce, 0o700); err != nil {
		return err
	}
	defer func() { _ = parent.RemoveAll(nonce) }()
	staged, err := openDirectoryAt(parent, nonce, false, 0)
	if err != nil {
		return err
	}
	defer func() { _ = staged.Close() }()
	for _, spec := range files {
		file, err := staged.OpenFile(spec.Name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, spec.Perm)
		if err != nil {
			return err
		}
		_, err = file.Write(spec.Data)
		if err == nil {
			err = file.Chmod(spec.Perm)
		}
		if err = errors.Join(err, file.Close()); err != nil {
			return err
		}
	}
	if err := verifyStagedDir(parent, nonce, files); err != nil {
		return err
	}
	// Writers use the root lock; refuse an unexpected target rather than
	// knowingly replacing an immutable generation.
	if _, err := parent.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return err
		}
		return ErrLinkConflict
	}
	if err := parent.Rename(nonce, name); err != nil {
		return err
	}
	return syncRootDirectory(parent)
}

func verifyStagedDir(parent *os.Root, name string, files []StagedFileSpec) error {
	dir, err := openDirectoryAt(parent, name, false, 0)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	// Bound the directory listing to one extra entry, just as file reads
	// are bounded to the expected length.
	d, err := dir.Open(".")
	if err != nil {
		return err
	}
	entries, err := d.ReadDir(len(files) + 1)
	closeErr := d.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return errors.Join(err, closeErr)
	}
	if closeErr != nil {
		return closeErr
	}
	if len(entries) != len(files) {
		return ErrLinkConflict
	}
	for _, file := range files {
		info, err := dir.Lstat(file.Name)
		if err != nil || !stageModesMatch(info.Mode(), file.Perm) || !info.Mode().IsRegular() {
			return ErrLinkConflict
		}
		got, err := ReadRegularAt(dir, file.Name, ReadPolicy{MaxBytes: int64(len(file.Data))})
		equal := err == nil && bytes.Equal(got, file.Data)
		clear(got)
		if !equal {
			return ErrLinkConflict
		}
		// Re-sync verified generations too: a prior stage may have returned
		// an error after publication, or the generation may have survived
		// an interrupted process. Identity and exact mode are checked again
		// on the opened handle before syncing.
		f, err := dir.OpenFile(file.Name, os.O_RDONLY|nonblock, 0)
		if err != nil {
			return err
		}
		actual, statErr := f.Stat()
		after, nameErr := dir.Lstat(file.Name)
		if statErr != nil || nameErr != nil || !actual.Mode().IsRegular() || !after.Mode().IsRegular() ||
			!stageModesMatch(actual.Mode(), file.Perm) || !stageModesMatch(after.Mode(), file.Perm) ||
			!os.SameFile(info, actual) || !os.SameFile(actual, after) {
			_ = f.Close()
			return ErrLinkConflict
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	return syncRootDirectory(dir)
}

// PromoteResult distinguishes an active symlink's visible replacement from
// successful parent-directory synchronization. Renamed is false for a
// no-op promotion of the expected active target. Durable reports synchronization
// of the link's directory, not an independent proof of the target's contents.
type PromoteResult struct {
	Renamed bool
	Durable bool
}

// PromoteLink switches one root-local symlink to a previously staged directory.
// The link must be a basename and target/expected must be clean relative paths
// (empty expected means the link is absent). Compare-and-swap is serialized by
// the caller's lock on this same stable root, as with StageDir. It is not a
// kernel CAS against unrelated processes bypassing the lock. The target must
// be an existing trusted non-symlink directory, never the root or active link.
//
// A post-rename sync error returns Renamed=true, Durable=false. Do not treat
// the generation as unselected or blindly roll back; read the current target
// under the lock and reconcile. PromoteLink does not prune previous targets.
func PromoteLink(root *os.Root, link, target, expected string) (PromoteResult, error) {
	return promoteLink(root, link, target, expected, syncRootDirectory)
}

func promoteLink(root *os.Root, link, target, expected string, syncDir func(*os.Root) error) (PromoteResult, error) {
	if root == nil || !cleanLocalPath(link) || link == "." || filepath.Base(link) != link ||
		!cleanLocalPath(target) || target == "." || target == link ||
		(expected != "" && (!cleanLocalPath(expected) || expected == "." || expected == link)) {
		return PromoteResult{}, fs.ErrInvalid
	}
	base, err := openDirectoryAt(root, ".", false, 0)
	if err != nil {
		return PromoteResult{}, err
	}
	defer func() { _ = base.Close() }()
	var old string
	info, err := base.Lstat(link)
	if err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return PromoteResult{}, ErrLinkConflict
		}
		old, err = base.Readlink(link)
		if err != nil {
			return PromoteResult{}, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return PromoteResult{}, err
	}
	if old != expected {
		return PromoteResult{}, ErrLinkConflict
	}
	dir, err := openDirectoryAt(base, target, false, 0)
	if err != nil {
		return PromoteResult{}, err
	}
	defer func() { _ = dir.Close() }()
	result := PromoteResult{}
	if old != target {
		tmp, err := randomName(".link-")
		if err != nil {
			return result, err
		}
		if err := base.Symlink(target, tmp); err != nil {
			return result, err
		}
		defer func() { _ = base.Remove(tmp) }()
		if err := base.Rename(tmp, link); err != nil {
			return result, err
		}
		result.Renamed = true
	}
	if err := syncDir(base); err != nil {
		return result, err
	}
	result.Durable = true
	return result, nil
}

func randomName(prefix string) (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(nonce[:]), nil
}
