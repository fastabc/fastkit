package cryptox

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/fastabc/fastkit/fsx"
)

// OpenOrInitFileKeyRing opens a private keyring directory (0700 on Unix).
// With autoInit, an absent or empty directory is initialized under an exclusive
// directory lock. The key is written before its active pointer; a partial ring
// never silently rekeys. Creating keys requires file and directory sync; on
// platforms without directory sync, provision the key and pointer separately.
// The caller is responsible for the durability of the directory's parent.
func OpenOrInitFileKeyRing(dir string, autoInit bool) (*FileKeyRing, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, fmt.Errorf("cryptox: empty keyring directory: %w", fs.ErrInvalid)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("cryptox: resolve keyring dir: %w", err)
	}
	root, resolved, err := fsx.OpenPrivateRoot(abs, fsx.PrivateRootOptions{Create: autoInit, Owner: fsx.OwnerCurrentUser})
	if err != nil {
		return nil, fmt.Errorf("cryptox: open keyring %q: %w", abs, err)
	}
	if autoInit {
		if err := ensureInitializedFileKeyRing(root); err != nil {
			_ = root.Close()
			return nil, err
		}
	}
	kr := &FileKeyRing{dir: resolved, root: root}
	if _, _, err := kr.Active(context.Background()); err != nil {
		_ = kr.Close()
		return nil, fmt.Errorf("cryptox: verify active key in %q: %w", resolved, err)
	}
	return kr, nil
}

func ensureInitializedFileKeyRing(root *os.Root) error {
	lock, err := fsx.AcquireDirLockAt(root)
	if err != nil {
		return fmt.Errorf("cryptox: lock keyring dir %q: %w", root.Name(), err)
	}
	defer func() { _ = lock.Release() }()

	if _, err := root.Lstat(activeKeyFileName); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	dirFile, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("cryptox: inspect keyring dir %q: %w", root.Name(), err)
	}
	// Only the stable directory lock entry may be present.
	names, err := dirFile.Readdirnames(2)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	if closeErr := dirFile.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("cryptox: read keyring dir %q: %w", root.Name(), err)
	}
	for _, name := range names {
		if name == ".lock" {
			continue
		}
		return fmt.Errorf("cryptox: keyring dir %q is missing active pointer but contains existing entry %q", root.Name(), name)
	}

	// Do not leave a key without an active pointer when the filesystem
	// cannot provide the required directory durability.
	if err := fsx.SyncRootDir(root); err != nil {
		return fmt.Errorf("cryptox: sync keyring directory: %w", err)
	}
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return fmt.Errorf("cryptox: generate encryption key: %w", err)
	}
	defer clear(key[:])

	if _, err := fsx.WriteFileAtomicAt(root, "v1.key", key[:], fsx.WriteOptions{
		Perm:     0o600,
		SyncFile: true,
		SyncDir:  true,
	}); err != nil {
		return fmt.Errorf("cryptox: write initial key: %w", err)
	}
	if _, err := fsx.WriteFileAtomicAt(root, activeKeyFileName, []byte("v1\n"), fsx.WriteOptions{
		Perm:     0o600,
		SyncFile: true,
		SyncDir:  true,
	}); err != nil {
		return fmt.Errorf("cryptox: write active key pointer: %w", err)
	}
	return nil
}
