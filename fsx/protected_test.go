package fsx

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/fastabc/fastkit/iox"
)

func openTestRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadRegularAtBoundedAndNoLinks(t *testing.T) {
	path := t.TempDir()
	root := openTestRoot(t, path)
	if err := os.Mkdir(filepath.Join(path, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(path, "nested", "value"), "ab\nc")
	writeFixture(t, filepath.Join(path, "empty"), "")
	policy := ReadPolicy{MaxBytes: 4, Permissions: OwnerOnly, RequireNonEmpty: true}
	name := filepath.Join("nested", "value")
	if got, err := ReadRegularAt(root, name, policy); err != nil || string(got) != "ab\nc" {
		t.Fatalf("protected read=%q err=%v", got, err)
	}
	if got, err := ReadProtectedFile(filepath.Join(path, name), policy); err != nil || string(got) != "ab\nc" {
		t.Fatalf("absolute read=%q err=%v", got, err)
	}
	short := policy
	short.MaxBytes = 3
	if got, err := ReadRegularAt(root, name, short); got != nil || !errors.Is(err, iox.ErrLimitExceeded) {
		t.Fatalf("limit=%q %v", got, err)
	}
	if got, err := ReadRegularAt(root, "empty", policy); got != nil || err == nil {
		t.Fatalf("nonempty accepted: %q %v", got, err)
	}
	if got, err := ReadRegularAt(root, "empty", ReadPolicy{}); len(got) != 0 || err != nil {
		t.Fatalf("empty accepted policy: %q %v", got, err)
	}
	for _, invalid := range []string{"", ".", "nested", "../value", filepath.Join(path, "nested", "value"), "nested" + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "empty"} {
		if got, err := ReadRegularAt(root, invalid, policy); err == nil || got != nil {
			t.Errorf("accepted unsafe/invalid name %q", invalid)
		}
	}
	if got, err := ReadRegularAt(root, name, ReadPolicy{MaxBytes: -1}); got != nil || !errors.Is(err, iox.ErrInvalidLimit) {
		t.Fatalf("invalid limit=%q %v", got, err)
	}
	if _, err := ReadRegularAt(root, name, ReadPolicy{MaxBytes: 4, Permissions: PermissionPolicy(255)}); err == nil {
		t.Fatal("accepted unknown permissions policy")
	}
	outside := t.TempDir()
	writeFixture(t, filepath.Join(outside, "value"), "nope")
	if err := os.Symlink(name, filepath.Join(path, "link")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := os.Symlink("nested", filepath.Join(path, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "value"), filepath.Join(path, "escape")); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{"link", "escape", filepath.Join("alias", "value")} {
		if got, err := ReadRegularAt(root, link, policy); err == nil || got != nil {
			t.Errorf("followed a symlink %q", link)
		}
	}
	if got, err := ReadProtectedFile(filepath.Join(path, "alias", "value"), policy); err == nil || got != nil {
		t.Fatal("absolute helper followed parent symlink")
	}
}

func TestRootsCreateConfinedDirectories(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	roots, err := NewRoots([]string{base})
	if err != nil {
		t.Fatal(err)
	}
	generation := filepath.Join(base, "a", "b")
	dir, err := roots.OpenOrCreateDir(generation, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	if err := dir.WriteFile("fixture", []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(generation, "fixture")); err != nil || string(b) != "inside" {
		t.Fatalf("created wrong path %q %v", b, err)
	}
	denied := filepath.Join(outside, "absent")
	if r, err := roots.OpenOrCreateDir(denied, 0o700); err == nil {
		_ = r.Close()
		t.Fatal("out-of-root mkdir accepted")
	}
	if _, err := os.Stat(denied); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("out-of-root directory side effect: %v", err)
	}
	if r, err := roots.OpenOrCreateDir(filepath.Join(base, "bad"), 0); err == nil {
		_ = r.Close()
		t.Fatal("zero creation mode accepted")
	}
	if err := os.Symlink(outside, filepath.Join(base, "escape")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := os.Symlink("a", filepath.Join(base, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(base, "escape", "absent"), filepath.Join(base, "alias", "absent")} {
		if r, err := roots.OpenOrCreateDir(path, 0o700); err == nil {
			_ = r.Close()
			t.Fatal("created through symlink")
		}
	}
	for _, path := range []string{denied, filepath.Join(base, "a", "absent")} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("mkdir through symlink side effect: %v", err)
		}
	}
}

func TestRootPinAndReplacedDirectory(t *testing.T) {
	parent := t.TempDir()
	current := filepath.Join(parent, "current")
	if err := os.Mkdir(current, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(current, "secret"), "old")
	root := openTestRoot(t, current)
	roots, err := NewRoots([]string{current})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(current, filepath.Join(parent, "old")); err != nil {
		t.Skipf("open directory rename unavailable: %v", err)
	}
	if err := os.Mkdir(current, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(current, "secret"), "bad")
	if got, err := ReadRegularAt(root, "secret", ReadPolicy{MaxBytes: 3}); err != nil || string(got) != "old" {
		t.Fatalf("pinned read redirected: %q %v", got, err)
	}
	if r, err := roots.OpenOrCreateDir(filepath.Join(current, "new"), 0o700); err == nil {
		_ = r.Close()
		t.Fatal("created in replaced root")
	}
	if _, err := os.Stat(filepath.Join(current, "new")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("replaced root mutated: %v", err)
	}
}
