//go:build !unix

package file

import "os"

func syncDirPath(string) error { return nil }

func privateDirModeOK(mode os.FileMode) bool { return mode.IsDir() }

func privateFileModeOK(mode os.FileMode) bool { return mode.IsRegular() }
