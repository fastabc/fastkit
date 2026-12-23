package domainmatch

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestNormalizeDomain(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"a.b", "a.b"},
		{"  .Foo.BAR.  ", "foo.bar"},
		{"a..b...c.d", "a.b.c.d"},
		{"...", ""},
	}
	for _, tc := range cases {
		if got := NormalizeDomain(tc.in); got != tc.want {
			t.Fatalf("NormalizeDomain(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFlatSuffixIndex(t *testing.T) {
	sm := NewSuffixMap[uint32](8)
	sm.Put("foo.bar", 10, nil)
	sm.Put("api.foo.bar", 5, nil)
	sm.Put("corp.local", 20, nil)

	idx := FreezeSuffixMap(sm)
	if idx.Len() != 3 {
		t.Fatalf("Len = %d, want 3", idx.Len())
	}
	if !idx.Has("v1.api.foo.bar") {
		t.Fatal("expected v1.api.foo.bar to match")
	}
	if idx.Has("notfoo.bar") {
		t.Fatal("unexpected match for notfoo.bar")
	}
	if idx.HasStrictSubdomain("foo.bar") {
		t.Fatal("apex foo.bar should not match strict subdomain")
	}
	if !idx.HasStrictSubdomain("sub.foo.bar") {
		t.Fatal("sub.foo.bar should match strict subdomain")
	}

	key, val, ok := idx.MatchLongest("v1.api.foo.bar")
	if !ok || key != "api.foo.bar" || val != 5 {
		t.Fatalf("MatchLongest = (%q, %d, %v), want (api.foo.bar, 5, true)", key, val, ok)
	}

	key, val, ok = idx.MatchBest("v1.api.foo.bar", func(a, b uint32) bool { return a < b }, nil)
	if !ok || key != "api.foo.bar" || val != 5 {
		t.Fatalf("MatchBest = (%q, %d, %v), want (api.foo.bar, 5, true)", key, val, ok)
	}

	exact := FreezeExactSet([]string{"Foo.BAR.", "baz.qux"})
	if !exact.HasExact("foo.bar") || exact.HasExact("sub.foo.bar") {
		t.Fatal("HasExact mismatch")
	}

	// FK-R05: oversized keys return an explicit error instead of being silently dropped.
	tooLong := strings.Repeat("a", MaxDomainBytes+1)
	if _, err := TryFreezeExactSet([]string{tooLong}); !errors.Is(err, ErrDomainTooLong) {
		t.Fatalf("TryFreezeExactSet(oversized) err = %v, want ErrDomainTooLong", err)
	}
	if _, err := TryFreezeExactMap(map[string]uint32{tooLong: 1}); !errors.Is(err, ErrDomainTooLong) {
		t.Fatalf("TryFreezeExactMap(oversized) err = %v, want ErrDomainTooLong", err)
	}
}

func TestACMatcher(t *testing.T) {
	patterns := []string{"alpha", "beta", "gamma", "中文"}
	ac, fallback := BuildAC(patterns, true)
	if ac == nil {
		t.Fatal("expected non-nil ACMatcher")
	}
	if len(fallback) != 1 || fallback[0] != 3 {
		t.Fatalf("fallback = %v, want [3]", fallback)
	}
	if !ac.MatchAny("svc-beta-test") {
		t.Fatal("expected MatchAny hit")
	}
	if ac.MatchAny("delta-only") {
		t.Fatal("unexpected MatchAny hit")
	}
	idx, ok := ac.MatchMin("my-gamma-beta-app")
	if !ok || idx != 1 {
		t.Fatalf("MatchMin = (%d, %v), want (1, true)", idx, ok)
	}
}

func BenchmarkFlatSuffixLookupExact(b *testing.B) {
	m := make(map[string]uint32, 10000)
	for i := range 10000 {
		m[fmt.Sprintf("svc-%d.internal.local", i)] = uint32(i)
	}
	idx := FreezeExactMap(m)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = idx.LookupExact("svc-4242.internal.local")
	}
}

func BenchmarkFlatSuffixMatchBest(b *testing.B) {
	sm := NewSuffixMap[uint32](10000)
	for i := range 10000 {
		sm.Put(fmt.Sprintf("zone-%d.local", i), uint32(i), nil)
	}
	idx := FreezeSuffixMap(sm)
	better := func(a, b uint32) bool { return a < b }
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, _ = idx.MatchBest("a.b.c.zone-4242.local", better, nil)
	}
}
