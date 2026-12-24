//go:build !unix

package fsx

import (
	"errors"
	"os"
)

// No Unix mode-bit authority on these systems. The operator must enforce
// equivalent ACLs on the directory and files.
func platformPermissionsAllow(_ os.FileMode, _ PermissionPolicy) bool { return true }

func stageModesMatch(_, _ os.FileMode) bool { return true }

func syncRootDirectory(_ *os.Root) error { return errors.ErrUnsupported }
