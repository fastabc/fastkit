package sysprobe

import (
	"testing"

	"github.com/fastabc/fastkit/automem"
)

func TestAppleProbeDoesNotAssumeProcessBudget(t *testing.T) {
	q := detectPlatformQuota()
	if q.Source != automem.SourceSystem && q.Source != automem.SourceNone {
		t.Fatalf("unexpected automatic process limit: %+v", q)
	}
}
