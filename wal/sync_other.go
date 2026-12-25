//go:build !unix

package wal

import "os"

// Non-Unix platforms do not support Unix directory fsync or POSIX mode bits;
// callers remain responsible for equivalent ACL isolation.
func syncDirPath(string) error { return nil }

func privateDirModeOK(mode os.FileMode) bool { return mode.IsDir() }

func privateFileModeOK(mode os.FileMode) bool { return mode.IsRegular() }
