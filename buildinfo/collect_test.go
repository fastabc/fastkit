package buildinfo

import (
	"runtime/debug"
	"testing"
)

func TestFormatShortVersion(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"", "dev"},
		{"   ", "dev"},
		{"dev", "dev"},
		{"v0.4.0", "v0.4.0"},
		{"0.4.0", "v0.4.0"},
		{"v0.0.0-20261226160859-db50c537afbe", "v0.0.0-db50c53"},
		{"v1.2.3-rc.1", "v1.2.3-rc.1"},
	} {
		if got := FormatShortVersion(tc.in); got != tc.want {
			t.Errorf("FormatShortVersion(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestCollectComponents(t *testing.T) {
	bi := &debug.BuildInfo{
		Main: debug.Module{Path: "example.com/app", Version: "(devel)"},
		Deps: []*debug.Module{
			{Path: "example.com/kit", Version: "v0.5.0"},
			{Path: "example.com/local", Version: "(devel)", Replace: &debug.Module{Path: "../local", Version: "(devel)"}},
			{Path: "example.com/fallback", Version: "v1.2.3"},
		},
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "0123456789abcdef1234"},
			{Key: "vcs.time", Value: "2027-01-02T10:00:00Z"},
		},
	}
	goMod := `
require example.com/missing v0.9.0
require (
	example.com/local v0.7.0 // comment
)
`
	info := collectComponentsFromBuildInfo(bi, "v2.0.0", CollectOptions{
		GoModFallback: goMod,
		Components: []ComponentSpec{
			{Name: "App", Module: "example.com/app"},
			{Name: "Kit", Module: "example.com/kit"},
			{Name: "Local", Module: "example.com/local"},
			{Name: "WithFallback", Module: "example.com/none", FallbackModules: []string{"example.com/fallback"}},
			{Name: "Baseline", Module: "example.com/missing"},
		},
	})
	if info.AppVersion != "v2.0.0" || info.Revision != "0123456789ab" || info.BuildTime != "2027-01-02T10:00:00Z" {
		t.Fatalf("unexpected header: %+v", info)
	}
	if len(info.Components) != 5 {
		t.Fatalf("components len = %d, want 5", len(info.Components))
	}
	want := []struct {
		ver   string
		local bool
	}{
		{"v2.0.0", true},
		{"v0.5.0", false},
		{"v0.7.0", true},
		{"v1.2.3", false},
		{"v0.9.0", true},
	}
	for i, w := range want {
		got := info.Components[i]
		if got.Version != w.ver || got.LocalDev != w.local {
			t.Errorf("component[%d] %s = (%q, local=%t), want (%q, local=%t)", i, got.Name, got.Version, got.LocalDev, w.ver, w.local)
		}
	}
}
