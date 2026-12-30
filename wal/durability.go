package wal

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/fastabc/fastkit/fsx"
)

// syncOpenPath also syncs the entries that make a newly created WAL and its
// private parents reachable after a crash. MkdirAll creates 0700 directories;
// include existing private current-user ancestors because an earlier failed
// Open may have created them without syncing them. The first enclosing
// non-private or foreign-owned directory is the pre-existing durable anchor.
// Its own parent is not our responsibility. Called during initialization or
// with ioMu held; callers must keep the resolved path stable.
func (l *Log) syncOpenPath() error {
	if l.pathSynced {
		return nil
	}
	for dir := l.dir; ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err != nil {
			return err
		}
		if err := l.syncDir(dir); err != nil {
			return fmt.Errorf("wal: sync directory path %s: %w", dir, err)
		}
		if filepath.Dir(dir) == dir || !privateOwnedDir(info) {
			break
		}
	}
	l.pathSynced = true
	return nil
}

// The owner check is an ancestry boundary, not a flush error.
func privateOwnedDir(info os.FileInfo) bool {
	return fsx.IsPrivateDirMode(info.Mode()) && fsx.CheckOwner(info, fsx.OwnerCurrentUser) == nil
}
