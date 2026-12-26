package fsx

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

type syntheticFileInfo struct {
	name string
	mode fs.FileMode
	sys  any
}

func (f syntheticFileInfo) Name() string       { return f.name }
func (f syntheticFileInfo) Size() int64        { return 0 }
func (f syntheticFileInfo) Mode() fs.FileMode  { return f.mode }
func (f syntheticFileInfo) ModTime() time.Time { return time.Time{} }
func (f syntheticFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f syntheticFileInfo) Sys() any           { return f.sys }

func TestCheckOwnerPoliciesAndFailClosed(t *testing.T) {
	if err := CheckOwner(nil, OwnerAny); err != nil {
		t.Fatalf("CheckOwner(nil, OwnerAny) = %v, want nil", err)
	}
	if err := CheckOwner(nil, OwnerCurrentUser); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("CheckOwner(nil, OwnerCurrentUser) = %v, want ErrInvalid", err)
	}
	if err := CheckOwner(syntheticFileInfo{name: "x"}, OwnerPolicy(99)); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("CheckOwner(invalid policy) = %v, want ErrInvalid", err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "secret.key")
	if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckOwner(info, OwnerCurrentUser); err != nil {
		t.Fatalf("CheckOwner(current user) = %v, want nil", err)
	}
	if err := CheckOwner(info, OwnerCurrentUserOrRoot); err != nil {
		t.Fatalf("CheckOwner(current user or root) = %v, want nil", err)
	}

	// Synthetic FileInfo lacking *syscall.Stat_t must fail closed on Unix.
	synth := syntheticFileInfo{name: "secret.key", mode: 0o600, sys: struct{}{}}
	err = CheckOwner(synth, OwnerCurrentUser)
	if runtime.GOOS != "windows" {
		if !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("CheckOwner(non-Stat_t, OwnerCurrentUser) = %v, want ErrPermission", err)
		}
		if err := CheckOwner(synth, OwnerCurrentUserOrRoot); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("CheckOwner(non-Stat_t, OwnerCurrentUserOrRoot) = %v, want ErrPermission", err)
		}
	} else if err != nil {
		t.Fatalf("CheckOwner on windows = %v, want nil", err)
	}
}

func TestReadPolicyAndPrivateRootOwnerEnforcement(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "priv")
	root, resolved, err := OpenPrivateRoot(dir, PrivateRootOptions{
		Create: true,
		Owner:  OwnerCurrentUser,
	})
	if err != nil {
		t.Fatalf("OpenPrivateRoot(OwnerCurrentUser): %v", err)
	}
	defer func() { _ = root.Close() }()

	if _, _, err := OpenPrivateRoot(dir, PrivateRootOptions{Owner: OwnerPolicy(42)}); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("OpenPrivateRoot(invalid owner policy) = %v, want ErrInvalid", err)
	}

	keyPath := filepath.Join(resolved, "kek.key")
	if err := os.WriteFile(keyPath, []byte("0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadProtectedFile(keyPath, ReadPolicy{
		MaxBytes:        64,
		Permissions:     OwnerOnly,
		Owner:           OwnerCurrentUser,
		RequireNonEmpty: true,
	})
	if err != nil || string(got) != "0123456789abcdef" {
		t.Fatalf("ReadProtectedFile(OwnerCurrentUser) = (%q, %v)", got, err)
	}
	if _, err := ReadRegularAt(root, "kek.key", ReadPolicy{
		MaxBytes:    64,
		Permissions: OwnerOnly,
		Owner:       OwnerPolicy(42),
	}); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("ReadRegularAt(invalid owner policy) = %v, want ErrInvalid", err)
	}
}
