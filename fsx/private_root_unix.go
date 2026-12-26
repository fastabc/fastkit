//go:build unix

package fsx

import "os"

func privateDirModeOK(mode os.FileMode) bool {
	return mode.IsDir() && mode.Perm() == 0o700
}

func privateFileModeOK(mode os.FileMode) bool {
	return mode.IsRegular() && mode.Perm() == 0o600
}
