package ruleset

import (
	"strings"
	"testing"

	"github.com/fastabc/fastkit/domainmatch"
)

func TestHostSetExactStrictInclusiveAndKeyword(t *testing.T) {
	s := CompileHostSet(
		[]string{"EXACT.example", "inclusive.example"},
		[]string{"strict.example", "inclusive.example"},
		[]string{"Alpha", "beta", "gamma", "测试", "alpha", ""},
	)
	if s.ac == nil || s.keywordCount != 4 || len(s.fallback) != 1 {
		t.Fatalf("expected ASCII DFA and one non-ASCII fallback: ac=%v count=%d fallback=%v", s.ac != nil, s.keywordCount, s.fallback)
	}
	for _, tc := range []struct {
		host string
		want bool
	}{
		{" EXACT.example. ", true}, {"child.exact.example", false},
		{"strict.example", false}, {"a.strict.example", true}, {"notstrict.example", false},
		{"inclusive.example", true}, {"a.b.inclusive.example", true},
		{"xALPHAx.example", true}, {"beta.example", true}, {"xgamma.example", true},
		{"x测试.example", true}, {"unlisted.example", false}, {"", false},
	} {
		if got := s.Match(tc.host); got != tc.want {
			t.Errorf("Match(%q)=%v, want %v", tc.host, got, tc.want)
		}
	}
	var empty HostSet
	if empty.Match("anything.example") || (*HostSet)(nil).MatchNormalized("anything.example") {
		t.Fatal("empty sets must not match")
	}
}

func TestHostSetFallbackRemainsExact(t *testing.T) {
	for _, tc := range []struct {
		name         string
		patterns     []string
		wantFallback int
	}{
		{"small", []string{"alpha", "测试"}, 2},
		{"state-cap", []string{"alpha", "beta", strings.Repeat("x", 32768)}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := CompileHostSet(nil, nil, tc.patterns)
			if s.ac != nil || len(s.fallback) != tc.wantFallback || !s.MatchNormalized("prealphapost.example") || s.MatchNormalized("none.example") {
				t.Fatal("fallback changed membership semantics")
			}
		})
	}
}

func TestHostSetNormalizedDoesNotAllocate(t *testing.T) {
	s := CompileHostSet([]string{"exact.example"}, []string{"strict.example"}, []string{"alpha", "beta", "gamma", "测试"})
	for _, host := range []string{"exact.example", "a.strict.example", "xgamma.example", "x测试.example", "miss.example"} {
		if n := testing.AllocsPerRun(100, func() { _ = s.MatchNormalized(host) }); n != 0 {
			t.Errorf("MatchNormalized(%q): %g allocs/run", host, n)
		}
	}
}

func FuzzHostSetMatchesLinearReference(f *testing.F) {
	exact := []string{"exact.example", "inclusive.example"}
	subdomains := []string{"strict.example", "inclusive.example"}
	keywords := []string{"alpha", "beta", "gamma", "测试"}
	s := CompileHostSet(exact, subdomains, keywords)
	for _, h := range []string{"exact.example", "strict.example", "x.strict.example", "BC.GAMMA.", "x测试.example", "a..inclusive.example", ""} {
		f.Add(h)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 1024 {
			t.Skip()
		}
		host := domainmatch.NormalizeDomain(raw)
		want := false
		for _, v := range exact {
			want = want || host == v
		}
		for _, v := range subdomains {
			want = want || strings.HasSuffix(host, "."+v)
		}
		for _, v := range keywords {
			want = want || strings.Contains(host, v)
		}
		if got := s.Match(raw); got != want {
			t.Errorf("Match(%q)=%v want %v", raw, got, want)
		}
	})
}

func BenchmarkHostSetNormalized(b *testing.B) {
	s := CompileHostSet([]string{"exact.example"}, []string{"strict.example"}, []string{"alpha", "beta", "gamma", "测试"})
	for _, host := range []string{"exact.example", "a.strict.example", "xgamma.example", "x测试.example", "miss.example"} {
		b.Run(host, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = s.MatchNormalized(host)
			}
		})
	}
}
