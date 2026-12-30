package systemd

import (
	"fmt"
	"strings"
)

// ManagedDir requests one directory beneath the base associated with a systemd
// directory directive. Name is a single plain directory component. Set Mode to
// a four-digit octal string; the default for an enabled directory is "0750".
type ManagedDir struct{ Name, Mode string }

// ManagedDirs selects the directories systemd should create. An empty ManagedDir
// omits its directives, including its mode. No directories are enabled by default.
type ManagedDirs struct{ State, Configuration, Logs ManagedDir }

type dirDirective struct {
	key string
	dir ManagedDir
}

func (ds ManagedDirs) entries() [3]dirDirective {
	return [3]dirDirective{
		{"StateDirectory", ds.State},
		{"ConfigurationDirectory", ds.Configuration},
		{"LogsDirectory", ds.Logs},
	}
}

func (ds ManagedDirs) validate() error {
	for _, e := range ds.entries() {
		if e.dir == (ManagedDir{}) {
			continue
		}
		if !serviceNameRe.MatchString(e.dir.Name) || strings.Contains(e.dir.Name, "..") {
			return fmt.Errorf("systemd: invalid %s name %q", e.key, e.dir.Name)
		}
		if e.dir.Mode != "" && !umaskRe.MatchString(e.dir.Mode) {
			return fmt.Errorf("systemd: invalid %sMode %q", e.key, e.dir.Mode)
		}
	}
	return nil
}

func (ds ManagedDirs) render(b *strings.Builder) {
	for _, e := range ds.entries() {
		if e.dir.Name == "" {
			continue
		}
		mode := e.dir.Mode
		if mode == "" {
			mode = "0750"
		}
		writeKV(b, e.key, e.dir.Name)
		writeKV(b, e.key+"Mode", mode)
	}
}
