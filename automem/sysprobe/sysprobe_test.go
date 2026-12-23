package sysprobe

import (
	"testing"

	"github.com/fastabc/fastkit/automem"
)

func TestEnableRegistersProber(t *testing.T) {
	defer automem.RegisterPlatformProber(nil)
	Enable()
	q := automem.DetectQuota()
	if q.Source == automem.SourceNone {
		t.Logf("quota source is none on this platform/environment: %+v", q)
	} else if q.LimitBytes <= 0 {
		t.Fatalf("expected positive limit bytes, got %+v", q)
	}
}
