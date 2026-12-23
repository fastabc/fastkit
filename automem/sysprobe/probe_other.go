//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly && !windows

package sysprobe

import "github.com/fastabc/fastkit/automem"

func detectPlatformQuota() automem.Quota                              { return automem.Quota{Source: automem.SourceNone} }
func isRAMBackedDir(string) bool                                      { return false }
func newPlatformHostAvailReader(automem.Quota) func() (uint64, bool)  { return nil }
func newPlatformOSUsageReader(automem.Quota) func() (uint64, uint64)  { return nil }
