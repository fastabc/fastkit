package buildinfo

import (
	"runtime"
	"runtime/debug"
	"strings"
)

// ComponentSpec declares one module to resolve from Go build info for system diagnostics.
type ComponentSpec struct {
	Name            string
	Module          string
	FallbackModules []string
	Description     string
}

// ComponentVersion describes a resolved component version linked into the running host binary.
type ComponentVersion struct {
	Name        string `json:"name"`
	Module      string `json:"module"`
	Version     string `json:"version"`
	LocalDev    bool   `json:"local_dev,omitempty"`
	Description string `json:"description,omitempty"`
}

// VersionsInfo is the shared wire payload for multi-component build diagnostics.
type VersionsInfo struct {
	AppVersion string             `json:"app_version"`
	GoVersion  string             `json:"go_version"`
	Platform   string             `json:"platform"`
	Revision   string             `json:"revision,omitempty"`
	BuildTime  string             `json:"build_time,omitempty"`
	Components []ComponentVersion `json:"components"`
}

// CollectOptions configures CollectComponents.
type CollectOptions struct {
	// GoModFallback provides go.mod contents as a version baseline when local replaces report "(devel)".
	GoModFallback string
	// Components lists host/SDK modules to include in the returned manifest.
	Components []ComponentSpec
}

// FormatShortVersion compacts long Go pseudo-versions (e.g. v0.0.0-20261226160859-db50c537afbe -> v0.0.0-db50c53).
func FormatShortVersion(v string) string {
	clean := strings.TrimSpace(v)
	if clean == "" {
		return "dev"
	}
	if match := pseudoVersion.FindStringSubmatch(clean); match != nil {
		base, _, _ := strings.Cut(clean, "-")
		return base + "-" + match[2][:7]
	}
	if strings.HasPrefix(clean, "v") || clean == "dev" {
		return clean
	}
	return "v" + clean
}

func parseGoModRequires(raw string) map[string]string {
	out := make(map[string]string)
	inBlock := false
	for line := range strings.SplitSeq(raw, "\n") {
		content, _, _ := strings.Cut(line, "//")
		fields := strings.Fields(content)
		if len(fields) == 0 {
			continue
		}
		if fields[0] == ")" {
			inBlock = false
			continue
		}
		if !inBlock {
			if fields[0] != "require" {
				continue
			}
			fields = fields[1:]
			if len(fields) == 1 && fields[0] == "(" {
				inBlock = true
				continue
			}
		}
		if len(fields) == 2 {
			out[fields[0]] = fields[1]
		}
	}
	return out
}

// CollectComponents reads compiled Go build metadata and resolves the requested component specs.
func CollectComponents(appVersion string, opts CollectOptions) VersionsInfo {
	bi, _ := debug.ReadBuildInfo()
	return collectComponentsFromBuildInfo(bi, appVersion, opts)
}

func collectComponentsFromBuildInfo(bi *debug.BuildInfo, appVersion string, opts CollectOptions) VersionsInfo {
	deps := make(map[string]*debug.Module)
	var rev, buildTime string
	if bi != nil {
		if bi.Main.Path != "" {
			deps[bi.Main.Path] = &bi.Main
		}
		for _, d := range bi.Deps {
			if d != nil {
				deps[d.Path] = d
			}
		}
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = strings.TrimSpace(s.Value)
				if len(rev) > 12 {
					rev = rev[:12]
				}
			case "vcs.time":
				buildTime = strings.TrimSpace(s.Value)
			}
		}
	}

	resolvedApp := strings.TrimSpace(appVersion)
	if resolvedApp == "" {
		resolvedApp = "dev"
	}

	modBaseline := parseGoModRequires(opts.GoModFallback)
	resolveDep := func(spec ComponentSpec) (string, bool) {
		paths := append([]string{spec.Module}, spec.FallbackModules...)
		for _, p := range paths {
			if p == "" {
				continue
			}
			if d, found := deps[p]; found && d != nil {
				localDev := d.Replace != nil && (d.Replace.Version == "" || d.Replace.Version == "(devel)")
				ver := strings.TrimSpace(d.Version)
				if d.Replace != nil && d.Replace.Version != "" && d.Replace.Version != "(devel)" {
					ver = strings.TrimSpace(d.Replace.Version)
				}
				if ver != "" && ver != "(devel)" {
					return ver, localDev
				}
				if base := strings.TrimSpace(modBaseline[p]); base != "" {
					return base, true
				}
				if bi != nil && d == &bi.Main {
					return resolvedApp, true
				}
				if localDev || ver == "(devel)" {
					return "dev", true
				}
			}
		}
		for _, p := range paths {
			if base := strings.TrimSpace(modBaseline[p]); base != "" {
				return base, true
			}
		}
		return "dev", false
	}

	components := make([]ComponentVersion, 0, len(opts.Components))
	for _, spec := range opts.Components {
		ver, localDev := resolveDep(spec)
		components = append(components, ComponentVersion{
			Name:        spec.Name,
			Module:      spec.Module,
			Version:     ver,
			LocalDev:    localDev,
			Description: spec.Description,
		})
	}

	return VersionsInfo{
		AppVersion: resolvedApp,
		GoVersion:  runtime.Version(),
		Platform:   runtime.GOOS + "/" + runtime.GOARCH,
		Revision:   rev,
		BuildTime:  buildTime,
		Components: components,
	}
}
