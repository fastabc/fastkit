package cryptox

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/fastabc/fastkit/fsx"
)

// OpenOrInitFileKeyRing opens a private 0700 AES-256-GCM keyring directory.
// When autoInit is true, an absent or empty directory is atomically initialized
// with a fresh 32-byte key "v1" under a directory lock. Non-empty directories
// missing the active pointer fail closed to avoid silent key divergence.
func OpenOrInitFileKeyRing(dir string, autoInit bool) (*FileKeyRing, error) {
	abs, err := filepath.Abs(strings.TrimSpace(dir))
	if err != nil {
		return nil, fmt.Errorf("cryptox: resolve keyring dir: %w", err)
	}
	if autoInit {
		if err := ensureInitializedFileKeyRing(abs); err != nil {
			return nil, err
		}
	}
	kr, err := OpenFileKeyRing(abs)
	if err != nil {
		return nil, fmt.Errorf("cryptox: open keyring %q: %w", abs, err)
	}
	if _, _, err := kr.Active(context.Background()); err != nil {
		_ = kr.Close()
		return nil, fmt.Errorf("cryptox: verify active key in %q: %w", abs, err)
	}
	return kr, nil
}

func ensureInitializedFileKeyRing(absDir string) error {
	root, _, err := fsx.OpenPrivateRoot(absDir, fsx.PrivateRootOptions{
		Create: true,
		Owner:  fsx.OwnerCurrentUser,
	})
	if err != nil {
		return fmt.Errorf("cryptox: open keyring dir %q: %w", absDir, err)
	}
	defer func() { _ = root.Close() }()

	lock, err := fsx.AcquireDirLockAt(root)
	if err != nil {
		return fmt.Errorf("cryptox: lock keyring dir %q: %w", absDir, err)
	}
	defer func() { _ = lock.Release() }()

	if _, err := root.Lstat(activeKeyFileName); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	dirFile, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("cryptox: inspect keyring dir %q: %w", absDir, err)
	}
	names, err := dirFile.Readdirnames(-1)
	if closeErr := dirFile.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("cryptox: read keyring dir %q: %w", absDir, err)
	}
	for _, name := range names {
		if name == ".lock" {
			continue
		}
		return fmt.Errorf("cryptox: keyring dir %q is missing active pointer but contains existing entry %q", absDir, name)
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
