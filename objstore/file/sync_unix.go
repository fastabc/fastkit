//go:build unix

package file

import (
	"errors"
	"os"
)

func syncDirPath(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func privateDirModeOK(mode os.FileMode) bool {
	return mode.IsDir() && mode.Perm() == 0o700
}

func privateFileModeOK(mode os.FileMode) bool {
	return mode.IsRegular() && mode.Perm() == 0o600
}
