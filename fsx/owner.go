package fsx

import (
	"io/fs"
	"os"
)

// OwnerPolicy selects the required Unix ownership of a protected file or
// directory. On non-Unix platforms ownership is delegated to OS ACLs.
type OwnerPolicy uint8

const (
	// OwnerAny imposes no UID ownership restriction (default).
	OwnerAny OwnerPolicy = iota
	// OwnerCurrentUser requires the Unix file UID to match os.Geteuid().
	OwnerCurrentUser
	// OwnerCurrentUserOrRoot allows os.Geteuid() or root (UID 0).
	OwnerCurrentUserOrRoot
)

// CheckOwner verifies that info satisfies policy. On Unix it fails closed with
// fs.ErrPermission if Stat_t metadata is unavailable or the UID does not match.
func CheckOwner(info os.FileInfo, policy OwnerPolicy) error {
	if policy > OwnerCurrentUserOrRoot {
		return fs.ErrInvalid
	}
	if policy == OwnerAny {
		return nil
	}
	if info == nil {
		return fs.ErrInvalid
	}
	return platformCheckOwner(info, policy)
}
