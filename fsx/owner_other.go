//go:build !unix

package fsx

import "os"

// Non-Unix platforms do not expose POSIX UID ownership; operators must enforce
// equivalent filesystem ACLs on directories and files.
func platformCheckOwner(_ os.FileInfo, _ OwnerPolicy) error { return nil }
