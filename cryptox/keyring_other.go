//go:build !unix

package cryptox

import "os"

// Non-Unix platforms do not expose POSIX mode-bit authority; operators must
// enforce equivalent filesystem ACLs on the key directory.
func privateKeyDirModeOK(mode os.FileMode) bool {
	return mode.IsDir()
}
