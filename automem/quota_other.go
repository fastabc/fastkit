//go:build !linux

package automem

func detectPlatformQuota() Quota {
	if p := currentProber(); p != nil {
		return p.DetectPlatformQuota()
	}
	return Quota{Source: SourceNone}
}

func isRAMBackedDir(dir string) bool {
	if p := currentProber(); p != nil {
		return p.IsRAMBackedDir(dir)
	}
	return false
}

func newPlatformHostAvailReader(quota Quota) func() (uint64, bool) {
	if p := currentProber(); p != nil {
		return p.NewHostAvailReader(quota)
	}
	return nil
}

func newPlatformOSUsageReader(quota Quota) func() (workingSet, totalRSS uint64) {
	if p := currentProber(); p != nil {
		return p.NewOSUsageReader(quota)
	}
	return nil
}
