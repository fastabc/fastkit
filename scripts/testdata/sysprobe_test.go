package consumer

import (
	"testing"

	"github.com/fastabc/fastkit/automem"
	"github.com/fastabc/fastkit/automem/sysprobe"
)

func TestExplicitSysprobe(t *testing.T) {
	defer automem.RegisterPlatformProber(nil)
	sysprobe.Enable()
	quota := automem.DetectQuota()
	if quota.Source != automem.SourceNone && quota.LimitBytes <= 0 {
		t.Fatalf("invalid detected memory budget: %+v", quota)
	}
}
