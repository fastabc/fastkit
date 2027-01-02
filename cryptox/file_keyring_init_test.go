package cryptox

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestOpenOrInitFileKeyRing(t *testing.T) {
	ctx := context.Background()

	t.Run("missing_dir_fails_when_autoInit_false", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "missing")
		if _, err := OpenOrInitFileKeyRing(dir, false); err == nil {
			t.Fatal("expected error when autoInit is false and dir is missing")
		}
	})

	t.Run("autoInit_creates_and_reopens_idempotently", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "keys")
		kr1, err := OpenOrInitFileKeyRing(dir, true)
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
		defer kr2.Close()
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
