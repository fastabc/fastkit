//go:build unix

package fsx

import (
	"io/fs"
	"os"
	"syscall"
)

func platformCheckOwner(info os.FileInfo, policy OwnerPolicy) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return fs.ErrPermission
	}
	euid := uint64(os.Geteuid())
	uid := uint64(st.Uid)
	switch policy {
	case OwnerCurrentUser:
		if uid == euid {
			return nil
		}
	case OwnerCurrentUserOrRoot:
		if uid == euid || uid == 0 {
			return nil
		}
	}
	return fs.ErrPermission
}
