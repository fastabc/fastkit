package ruleset

import (
	"strings"
	"testing"
)

func TestClashPayloadBoundaries(t *testing.T) {
	for _, format := range []Format{FormatAuto, FormatClashDomain} {
		for _, indent := range []string{"", "  "} {
			src := "payload: # rules\n" + indent + "- good.example\nmetadata:\n  groups:\n  - other.example\n"
			_, _, err := Parse(strings.NewReader(src), format, ParseOptions{Strict: true})
			if err == nil || !strings.Contains(err.Error(), "line 3") {
				t.Errorf("%s strict: %v", format, err)
			}
			rs, rep, err := Parse(strings.NewReader(src), format, ParseOptions{})
			if err != nil || rep.Added != 1 || !rs.Compile().MatchHost("good.example") || rs.Compile().MatchHost("other.example") {
				t.Errorf("%s: %+v %v", format, rep, err)
			}
		}
	}
	for _, src := range []string{"payload: []\n", "payload:\n - good.example\n", "- good.example\n", "good.example\n"} {
		if _, _, err := Parse(strings.NewReader(src), FormatAuto, ParseOptions{Strict: true}); err != nil {
			t.Error(err)
		}
	}
	// Metadata must not select the detected format, even when it comes first.
	rs, rep, err := Parse(strings.NewReader("tags:\n- DOMAIN-SUFFIX,bad.example\npayload:\n- 2001:db8::/32\n"), FormatAuto, ParseOptions{})
	if err != nil || rep.Format != FormatClashIPCIDR || rep.Added != 1 || len(rs.IPCIDRs) != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
}

func TestClashSingleDocumentIndicators(t *testing.T) {
	for _, tc := range []struct {
		body string
		kind Format
	}{
		{"- 192.0.2.0/24", FormatClashIPCIDR}, {"  - good.example", FormatClashDomain}, {"  - DOMAIN-SUFFIX,good.example", FormatClashClassical},
	} {
		data := "\ufeff--- # start\npayload:\n" + tc.body + "\n... # end\n"
		for _, format := range []Format{FormatAuto, tc.kind} {
			rs, rep, e := Parse(strings.NewReader(data), format, ParseOptions{Strict: true})
			if e != nil || rep.Format != tc.kind || rep.Added != 1 || rs.Compile().MatchHost("---") {
				t.Fatalf("%s %s: %#v %v", tc.kind, format, rep, e)
			}
			for _, tail := range []string{"---\npayload:\n  - another.example\n", "another.example\n"} {
				if _, _, err := Parse(strings.NewReader(data+tail), format, ParseOptions{Strict: true}); err == nil || !strings.Contains(err.Error(), "line 5") {
					t.Fatalf("expected line 5: %v", err)
				}
				rs, rep, e = Parse(strings.NewReader(data+tail), format, ParseOptions{})
				if e != nil || rep.Format != tc.kind || rep.Added != 1 || len(rep.Skipped) != 1 || rs.Compile().MatchHost("another.example") {
					t.Fatalf("imported extra document: %#v %v", rep, e)
				}
			}
		}
	}
	for _, data := range []string{"---\n---\npayload:\n - nope.example\n", "payload:\n - good.example\n---\npayload:\n - nope.example\n"} {
		if _, _, e := Parse(strings.NewReader(data), FormatAuto, ParseOptions{Strict: true}); e == nil {
			t.Fatalf("accepted two documents: %q", data)
		}
	}
}
