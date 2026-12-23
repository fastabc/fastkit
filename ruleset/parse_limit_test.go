package ruleset

import (
	"errors"
	"strings"
	"testing"

	"github.com/fastabc/fastkit/iox"
)

func TestParseEnforcesInputLimit(t *testing.T) {
	const body = "a.example\n"
	rs, _, err := Parse(strings.NewReader(body), FormatClashDomain, ParseOptions{MaxInputBytes: int64(len(body))})
	if err != nil || !rs.Compile().MatchHost("a.example") {
		t.Fatalf("exact-limit rule set not accepted: %v", err)
	}
	rs, report, err := Parse(strings.NewReader(body), FormatAuto, ParseOptions{MaxInputBytes: int64(len(body) - 1)})
	if !errors.Is(err, iox.ErrLimitExceeded) || rs != nil || report != nil {
		t.Fatalf("oversized input was not rejected before parsing: %v", err)
	}
}
