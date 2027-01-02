package buildinfo

import (
	"runtime"
	"runtime/debug"
	"testing"
)

func TestResolveBuildInfo(t *testing.T) {
	info := &debug.BuildInfo{
		Main: debug.Module{Path: "github.com/fastabc/fastkit", Version: "v0.2.0-0.20261223090000-abcdef123456"},
		Settings: []debug.BuildSetting{
			{Key: "vcs.modified", Value: "true"},
		},
	}
	m := resolveFromBuildInfo(info, "github.com/fastabc/fastkit", "", "", "2026-12-23T09:00:00Z")
	if m.Commit != "abcdef123456" || m.CommitTime != "2026-12-23T09:00:00Z" || !m.Dirty || m.BuildTime != "2026-12-23T09:00:00Z" {
		t.Fatalf("unexpected meta: %+v", m)
	}
	dep := &debug.BuildInfo{
		Main: debug.Module{Path: "github.com/example/consumer"},
		Deps: []*debug.Module{{Path: "github.com/fastabc/fastkit", Version: "v0.2.0"}},
	}
	dm := resolveFromBuildInfo(dep, "github.com/fastabc/fastkit", "", "", "")
	if dm.Version != "v0.2.0" {
		t.Fatalf("dep version = %q, want v0.2.0", dm.Version)
	}
}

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
		{"v1.2.4-0.20261226160859-db50c537afbe", "v1.2.4-db50c53"},
		{"v1.2.3-rc.1.0.20261226160859-db50c537afbe", "v1.2.3-db50c53"},
		{"v1.2.3-20261226160859-not-a-hash", "v1.2.3-20261226160859-not-a-hash"},
		{"v1.2.3-20261226160859-notahexhash", "v1.2.3-20261226160859-notahexhash"},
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
require	example.com/missing v0.9.0
require	(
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
			{Name: "AppAlias", Module: "example.com/parent", FallbackModules: []string{"example.com/app"}},
		},
	})
	if info.AppVersion != "v2.0.0" || info.Revision != "0123456789ab" || info.BuildTime != "2027-01-02T10:00:00Z" {
		t.Fatalf("unexpected header: %+v", info)
	}
	if len(info.Components) != 6 {
		t.Fatalf("components len = %d, want 6", len(info.Components))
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
		{"v2.0.0", true},
	}
	for i, w := range want {
		got := info.Components[i]
		if got.Version != w.ver || got.LocalDev != w.local {
			t.Errorf("component[%d] %s = (%q, local=%t), want (%q, local=%t)", i, got.Name, got.Version, got.LocalDev, w.ver, w.local)
		}
	}
}

func TestComponentDiagnostics(t *testing.T) {
	live := CollectComponents("", CollectOptions{})
	if live.AppVersion != "dev" || live.GoVersion != runtime.Version() || live.Platform != runtime.GOOS+"/"+runtime.GOARCH || live.Components == nil {
		t.Fatal("runtime diagnostics missing")
	}
	const path = "example.com/kit"
	opts := CollectOptions{Components: []ComponentSpec{{Module: path}}}
	for _, tc := range []struct {
		name, original, replacement, want string
		local                             bool
	}{
		{"pinned_fork", "v1.0.0", "v2.0.0", "v2.0.0", false},
		{"local_replace_uses_requested_version", "v1.0.0", "", "v1.0.0", true},
		{"unversioned_local", "(devel)", "", "dev", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bi := &debug.BuildInfo{Deps: []*debug.Module{nil, {Path: path, Version: tc.original, Replace: &debug.Module{Path: "other", Version: tc.replacement}}}}
			got := collectComponentsFromBuildInfo(bi, "", opts).Components[0]
			if got.Version != tc.want || got.LocalDev != tc.local {
				t.Errorf("version=%s local=%t; want %s,%t", got.Version, got.LocalDev, tc.want, tc.local)
			}
		})
	}
}
