//go:build !unix

package fsx

import "os"

// Non-Unix platforms do not expose POSIX mode-bit authority; operators must
// enforce equivalent filesystem ACLs on the directory and files.
func privateDirModeOK(mode os.FileMode) bool {
	return mode.IsDir()
}

func privateFileModeOK(mode os.FileMode) bool {
	return mode.IsRegular()
}
