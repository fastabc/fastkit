package domainmatch

import "testing"

func TestUnicodeNormalization(t *testing.T) {
	if got := NormalizeDomain("\u00a0Éxample.COM.\u2003"); got != "éxample.com" {
		t.Errorf("NormalizeDomain: %q", got)
	}
	if got := NormalizeHost("Éxample.com"); got != "éxample.com" {
		t.Errorf("NormalizeHost: %q", got)
	}
}
