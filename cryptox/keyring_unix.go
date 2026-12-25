//go:build unix

package cryptox

import "os"

func privateKeyDirModeOK(mode os.FileMode) bool {
	return mode.IsDir() && mode.Perm() == 0o700
}
