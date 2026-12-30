package systemd

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Render validates spec and formats a deterministic hardened systemd unit file.
func Render(spec ServiceSpec) (string, error) {
	s := spec.normalized()
	if err := s.validate(); err != nil {
		return "", err
	}
	s.Name = strings.TrimSuffix(s.Name, ".service")
	var b strings.Builder
	for _, comment := range s.HeaderComments {
		b.WriteString("# ")
		b.WriteString(strings.TrimSpace(comment))
		b.WriteByte('\n')
	}

	b.WriteString("[Unit]\n")
	if s.Description != "" {
		writeKV(&b, "Description", s.Description)
	}
	if s.Documentation != "" {
		writeKV(&b, "Documentation", s.Documentation)
	}
	if s.DefaultDependencies != nil {
		writeBool(&b, "DefaultDependencies", *s.DefaultDependencies)
	}
	if len(s.After) > 0 {
		writeKV(&b, "After", strings.Join(s.After, " "))
	}
	if len(s.Wants) > 0 {
		writeKV(&b, "Wants", strings.Join(s.Wants, " "))
	}
	if len(s.Before) > 0 {
		writeKV(&b, "Before", strings.Join(s.Before, " "))
	}
	for _, p := range s.ConditionPathExists {
		writeKV(&b, "ConditionPathExists", p)
	}

	b.WriteString("\n[Service]\n")
	writeKV(&b, "Type", string(s.Type))
	if s.RemainAfterExit {
		writeBool(&b, "RemainAfterExit", true)
	}
	if s.User != "" {
		writeKV(&b, "User", s.User)
	}
	if s.Group != "" {
		writeKV(&b, "Group", s.Group)
	}
	for _, ef := range s.EnvironmentFiles {
		val := ef.Path
		if ef.Optional {
			val = "-" + val
		}
		writeKV(&b, "EnvironmentFile", val)
	}
	for _, pre := range s.ExecStartPre {
		writeKV(&b, "ExecStartPre", pre)
	}
	writeKV(&b, "ExecStart", s.ExecStart)
	if s.Type != TypeNotifyReload && s.ExecReload != "" {
		writeKV(&b, "ExecReload", s.ExecReload)
	}
	if s.Restart != "" {
		writeKV(&b, "Restart", s.Restart)
	}
	if s.RestartDelay > 0 {
		writeKV(&b, "RestartSec", formatDuration(s.RestartDelay))
	}
	if s.WatchdogTimeout > 0 {
		writeKV(&b, "WatchdogSec", formatDuration(s.WatchdogTimeout))
	}
	if s.KillSignal != "" {
		writeKV(&b, "KillSignal", s.KillSignal)
	}
	if s.StopTimeout > 0 {
		writeKV(&b, "TimeoutStopSec", formatDuration(s.StopTimeout))
	}
	if s.LimitNOFILE > 0 {
		writeKV(&b, "LimitNOFILE", strconv.Itoa(s.LimitNOFILE))
	}
	if s.UMask != "" {
		writeKV(&b, "UMask", s.UMask)
	}
	if s.ManagedDirectories {
		writeKV(&b, "StateDirectory", s.Name)
		writeKV(&b, "StateDirectoryMode", s.DirectoryMode)
		writeKV(&b, "ConfigurationDirectory", s.Name)
		writeKV(&b, "ConfigurationDirectoryMode", s.DirectoryMode)
		writeKV(&b, "LogsDirectory", s.Name)
		writeKV(&b, "LogsDirectoryMode", s.DirectoryMode)
	}
	switch s.HardeningMode {
	case HardeningDefault:
		if s.Type != TypeOneShot {
			writeHardening(&b, DefaultHardening())
		}
	case HardeningCustom:
		writeHardening(&b, s.Hardening)
	}
	if len(s.ReadWritePaths) > 0 {
		writeKV(&b, "ReadWritePaths", strings.Join(s.ReadWritePaths, " "))
	}
	for _, cred := range s.Credentials {
		writeKV(&b, "LoadCredential", cred.Name+":"+cred.SourcePath)
	}
	if len(s.Capabilities) > 0 {
		caps := strings.Join(s.Capabilities, " ")
		writeKV(&b, "AmbientCapabilities", caps)
		writeKV(&b, "CapabilityBoundingSet", caps)
	}

	b.WriteString("\n[Install]\n")
	writeKV(&b, "WantedBy", s.WantedBy)
	return b.String(), nil
}

func writeKV(b *strings.Builder, key, value string) {
	b.WriteString(key)
	b.WriteByte('=')
	b.WriteString(value)
	b.WriteByte('\n')
}

func writeBool(b *strings.Builder, key string, value bool) {
	if value {
		writeKV(b, key, "yes")
	} else {
		writeKV(b, key, "no")
	}
}

func formatDuration(d time.Duration) string {
	if d%time.Second == 0 {
		return fmt.Sprintf("%ds", int64(d/time.Second))
	}
	if d%time.Millisecond == 0 {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%dus", d.Microseconds())
}

func writeHardening(b *strings.Builder, h HardeningOptions) {
	if h.NoNewPrivileges {
		writeKV(b, "NoNewPrivileges", "true")
	}
	if h.ProtectSystem != "" {
		writeKV(b, "ProtectSystem", h.ProtectSystem)
	}
	if h.ProtectHome {
		writeKV(b, "ProtectHome", "true")
	}
	if h.PrivateTmp {
		writeKV(b, "PrivateTmp", "true")
	}
	if h.ProtectKernelTunables {
		writeKV(b, "ProtectKernelTunables", "true")
	}
	if h.ProtectKernelModules {
		writeKV(b, "ProtectKernelModules", "true")
	}
	if h.ProtectControlGroups {
		writeKV(b, "ProtectControlGroups", "true")
	}
	if h.RestrictSUIDSGID {
		writeKV(b, "RestrictSUIDSGID", "true")
	}
	if h.LockPersonality {
		writeKV(b, "LockPersonality", "true")
	}
}
