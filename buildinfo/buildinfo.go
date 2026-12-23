package buildinfo

import (
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

// Meta identifies a module's build version and commit metadata.
type Meta struct {
	Version    string `json:"version"`
	Commit     string `json:"commit,omitempty"`
	CommitTime string `json:"commit_time,omitempty"`
	BuildTime  string `json:"build_time,omitempty"`
	Dirty      bool   `json:"dirty,omitempty"`
	GoVersion  string `json:"go_version"`
}

var pseudoVersion = regexp.MustCompile(`^v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)-(?:(?:[0-9A-Za-z.-]+\.)?0\.)?([0-9]{14})-([0-9a-f]{12})(?:\+(?:incompatible|dirty))?$`)

// Resolve inspects debug.ReadBuildInfo() alongside linker-injected values for modulePath.
func Resolve(modulePath, ldVersion, ldCommit, ldBuildTime string) Meta {
	info, _ := debug.ReadBuildInfo()
	return resolveFromBuildInfo(info, modulePath, ldVersion, ldCommit, ldBuildTime)
}

func resolveFromBuildInfo(info *debug.BuildInfo, modulePath, ldVersion, ldCommit, ldBuildTime string) Meta {
	meta := Meta{
		Version:   "dev",
		Commit:    strings.TrimSpace(ldCommit),
		BuildTime: strings.TrimSpace(ldBuildTime),
		GoVersion: runtime.Version(),
	}
	if info != nil {
		if info.Main.Path == modulePath {
			for _, setting := range info.Settings {
				switch setting.Key {
				case "vcs.revision":
					if meta.Commit == "" {
						meta.Commit = setting.Value
					}
				case "vcs.time":
					meta.CommitTime = setting.Value
				case "vcs.modified":
					meta.Dirty = setting.Value == "true"
				}
			}
			if v := info.Main.Version; v != "" && v != "(devel)" {
				meta.Version = v
			} else if meta.Commit != "" {
				rev := meta.Commit[:min(12, len(meta.Commit))]
				meta.Version = "dev-" + rev
				if meta.Dirty {
					meta.Version += "-dirty"
				}
			}
		} else {
			for _, dep := range info.Deps {
				if dep == nil || dep.Path != modulePath {
					continue
				}
				if dep.Replace != nil {
					dep = dep.Replace
				}
				if dep.Version != "" && dep.Version != "(devel)" {
					meta.Version = dep.Version
				}
				break
			}
		}
	}
	if rel := strings.TrimSpace(ldVersion); rel != "" {
		meta.Version = rel
	}
	if match := pseudoVersion.FindStringSubmatch(meta.Version); match != nil {
		if stamp, err := time.Parse("20060102150405", match[1]); err == nil && (meta.Commit == "" || strings.HasPrefix(meta.Commit, match[2])) {
			if meta.Commit == "" {
				meta.Commit = match[2]
			}
			if meta.CommitTime == "" {
				meta.CommitTime = stamp.Format(time.RFC3339)
			}
		}
	}
	return meta
}
