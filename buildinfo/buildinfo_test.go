package buildinfo

import (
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
