//go:build unix

package fsx

import (
	"errors"
	"os"
)

func platformPermissionsAllow(mode os.FileMode, policy PermissionPolicy) bool {
	switch policy {
	case OperatorManaged:
		return mode.Perm()&0o022 == 0
	case OwnerOnly:
		return mode.Perm() == 0o400 || mode.Perm() == 0o600
	case GroupReadable:
		switch mode.Perm() {
		case 0o400, 0o600, 0o440, 0o640:
			return true
		}
	}
	return false
}

func stageModesMatch(got, want os.FileMode) bool { return got.Perm() == want.Perm() }

func syncRootDirectory(root *os.Root) error {
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
