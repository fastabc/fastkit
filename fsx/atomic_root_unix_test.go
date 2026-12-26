//go:build unix

package fsx

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteFileAtomicAtPinsRenamedDirectory(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "root")
	moved := filepath.Join(parent, "moved")
	other := filepath.Join(parent, "unrelated")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(moved, "state")); err != nil {
		t.Fatal(err)
	}
	res, err := WriteFileAtomicAt(root, "state", []byte("pinned"), WriteOptions{Perm: 0o600, SyncFile: true, SyncDir: true})
	if err != nil || !res.Renamed || !res.Durable {
		t.Fatalf("commit: %+v %v", res, err)
	}
	if got, err := os.ReadFile(other); err != nil || string(got) != "untouched" {
		t.Fatalf("unrelated file changed: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(moved, "state")); err != nil || string(got) != "pinned" {
		t.Fatalf("pinned file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state")); !os.IsNotExist(err) {
		t.Fatalf("replacement directory was written: %v", err)
	}
	st, err := os.Lstat(filepath.Join(moved, "state"))
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", st, err)
	}
}
