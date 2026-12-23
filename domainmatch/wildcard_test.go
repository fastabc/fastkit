package domainmatch

import "testing"

func TestWildcardAndAuthority(t *testing.T) {
	if got := StripAuthority(" [2001:db8::1]:443 "); got != "2001:db8::1" {
		t.Fatalf("StripAuthority(v6:port) = %q", got)
	}
	if got := StripAuthority("2001:db8::1"); got != "2001:db8::1" {
		t.Fatalf("StripAuthority(bare v6) = %q", got)
	}
	if got := NormalizeHost("API.Example.COM.:8443"); got != "api.example.com" {
		t.Fatalf("NormalizeHost = %q", got)
	}

	cases := []struct {
		pat, host string
		want      bool
	}{
		{"*.example.com", "api.example.com:443", true},
		{"*.example.com", "a.b.example.com", false},
		{"*.example.com", "example.com", false},
		{"*.example.com", "API.EXAMPLE.COM.", true},
		{"api.example.com", "api.example.com", true},
		{"", "anything.local", true},
	}
	for _, tc := range cases {
		if got := MatchWildcard(tc.pat, tc.host); got != tc.want {
			t.Errorf("MatchWildcard(%q, %q) = %v, want %v", tc.pat, tc.host, got, tc.want)
		}
	}
	if !MatchWildcardAny([]string{"exact.local", "*.svc.local"}, "a.svc.local") {
		t.Fatal("expected MatchWildcardAny hit")
	}
	for _, good := range []string{"example.com", "*.example.com", "192.0.2.1", "2001:db8::1"} {
		if err := ValidatePattern(good); err != nil {
			t.Errorf("ValidatePattern(%q) unexpected error: %v", good, err)
		}
	}
	for _, bad := range []string{"", "localhost", "*.192.0.2.1", "*.*.example.com", "-bad.example.com"} {
		if err := ValidatePattern(bad); err == nil {
			t.Errorf("ValidatePattern(%q) expected error", bad)
		}
	}
}

func BenchmarkMatchWildcardNormalized(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = MatchWildcardNormalized("*.example.com", "api.example.com")
	}
}
