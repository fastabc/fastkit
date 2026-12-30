//go:build unix

package fsx

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

var wantSyncDirErr error

func TestSyncDirRejectsRegularFile(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "regular")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := SyncDir(f.Name()); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("SyncDir(file)=%v", err)
	}
}
