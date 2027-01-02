package cryptox

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/fastabc/fastkit/fsx"
)

func TestOpenOrInitFileKeyRing(t *testing.T) {
	ctx := t.Context()

	t.Run("blank_path_is_not_the_current_directory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		for _, input := range []string{"", "   "} {
			for _, init := range []bool{false, true} {
				k, err := OpenOrInitFileKeyRing(input, init)
				if k != nil {
					_ = k.Close()
				}
				if !errors.Is(err, fs.ErrInvalid) {
					t.Errorf("empty path with init=%t: got %v, want fs.ErrInvalid", init, err)
				}
			}
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatalf("current working directory changed; entries=%d, err=%v", len(entries), err)
		}
	})

	t.Run("missing_dir_fails_when_autoInit_false", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "missing")
		if _, err := OpenOrInitFileKeyRing(dir, false); err == nil {
			t.Fatal("expected error when autoInit is false and dir is missing")
		}
	})

	t.Run("autoInit_creates_and_reopens_idempotently", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "keys")
		kr1, err := OpenOrInitFileKeyRing(dir, true)
		if runtime.GOOS == "windows" {
			if !errors.Is(err, errors.ErrUnsupported) {
				t.Fatalf("expected directory sync unsupported; got %v", err)
			}
			for _, name := range []string{"v1.key", activeKeyFileName} {
				if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("partial initialization: %s, %v", name, err)
				}
			}
			// Operator-provisioned keys continue to work without directory sync.
			k := randomKey32(t)
			if err := os.WriteFile(filepath.Join(dir, "v1.key"), k[:], 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, activeKeyFileName), []byte("v1"), 0600); err != nil {
				t.Fatal(err)
			}
			kr1, err = OpenOrInitFileKeyRing(dir, true)
		}
		if err != nil {
			t.Fatalf("initial OpenOrInitFileKeyRing: %v", err)
		}
		id1, key1, err := kr1.Active(ctx)
		if err != nil || id1 != "v1" {
			t.Fatalf("Active() = (%q, %v), want v1", id1, err)
		}
		if err := kr1.Close(); err != nil {
			t.Fatal(err)
		}

		if runtime.GOOS != "windows" {
			for _, name := range []string{"v1.key", activeKeyFileName} {
				fi, err := os.Stat(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				if fi.Mode().Perm() != 0o600 {
					t.Fatalf("%s perm = %o, want 0600", name, fi.Mode().Perm())
				}
			}
		}

		kr2, err := OpenOrInitFileKeyRing(dir, true)
		if err != nil {
			t.Fatalf("reopen OpenOrInitFileKeyRing: %v", err)
		}
		t.Cleanup(func() {
			if err := kr2.Close(); err != nil {
				t.Errorf("close kr2: %v", err)
			}
		})
		id2, key2, err := kr2.Active(ctx)
		if err != nil || id2 != id1 || key2 != key1 {
			t.Fatalf("reopened key diverged: id=%q err=%v", id2, err)
		}
	})

	t.Run("partial_dir_without_active_fails_closed", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "partial")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "stray.key"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenOrInitFileKeyRing(dir, true); err == nil {
			t.Fatal("expected partial dir without active pointer to fail closed")
		}
	})
}

func TestInitializePinnedKeyRing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory rename and sync semantics are Unix-specific")
	}
	dir := filepath.Join(t.TempDir(), "ring")
	r, _, err := fsx.OpenPrivateRoot(dir, fsx.PrivateRootOptions{Create: true, Owner: fsx.OwnerCurrentUser})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Errorf("close r: %v", err)
		}
	})
	if err := os.Rename(dir, dir+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := ensureInitializedFileKeyRing(r); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (&FileKeyRing{root: r}).Active(t.Context()); err != nil {
		t.Fatal(err)
	}
	if items, err := os.ReadDir(dir); err != nil || len(items) != 0 {
		t.Fatalf("replacement directory touched: entries=%d err=%v", len(items), err)
	}
}
