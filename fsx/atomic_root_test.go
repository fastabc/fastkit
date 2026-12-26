package fsx

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"testing"
)

func TestWriteFileAtomicAt(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	}()
	for _, name := range []string{"", ".", "..", "a/b", "../outside"} {
		if res, err := WriteFileAtomicAt(root, name, []byte("bad"), WriteOptions{}); !errors.Is(err, fs.ErrInvalid) || res.Renamed {
			t.Fatalf("invalid basename %q: %+v %v", name, res, err)
		}
	}
	if res, err := WriteFileAtomicAt(root, "state", []byte("old"), WriteOptions{Perm: 0o600, SyncFile: true}); err != nil || !res.Renamed || res.Durable {
		t.Fatalf("first: %+v %v", res, err)
	}
	expected := errors.New("synthetic directory sync error")
	res, err := writeFileAtomicAt(root, "state", []byte("new"), WriteOptions{Perm: 0o600, SyncFile: true, SyncDir: true}, func(*os.Root) error { return expected })
	if !errors.Is(err, expected) || !res.Renamed || res.Durable {
		t.Fatalf("post-rename fault: %+v %v", res, err)
	}
	got, err := root.ReadFile("state")
	if err != nil || !bytes.Equal(got, []byte("new")) {
		t.Fatalf("visible file: %s %v", got, err)
	}
	if err := root.Mkdir("directory", 0o700); err != nil {
		t.Fatal(err)
	}
	if res, err := WriteFileAtomicAt(root, "directory", []byte("bad"), WriteOptions{}); err == nil || res.Renamed {
		t.Fatalf("failed rename: %+v %v", res, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("uncommitted temp leaked: %v %v", entries, err)
	}
}
