package systemd

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
)

// DefaultUnitDir is the standard Linux directory for local systemd units.
const DefaultUnitDir = "/etc/systemd/system"

// ErrUnsupportedOS indicates that live systemd management requires Linux with systemctl.
var ErrUnsupportedOS = errors.New("systemd: live unit management requires Linux with systemctl")

// ServiceType selects the systemd [Service] Type= directive.
type ServiceType string

const (
	TypeSimple       ServiceType = "simple"
	TypeNotify       ServiceType = "notify"
	TypeNotifyReload ServiceType = "notify-reload"
	TypeOneShot      ServiceType = "oneshot"
)

// EnvironmentFile represents an EnvironmentFile= entry.
type EnvironmentFile struct {
	Path     string
	Optional bool
}

// CredentialBinding represents a LoadCredential=<Name>:<SourcePath> entry.
type CredentialBinding struct {
	Name       string
	SourcePath string
}

// ParseCredentialBinding parses the CLI form name:/absolute/path. It validates
// the unit directive syntax, not access to or the trustworthiness of the file.
// ServiceSpec validates duplicate names when the complete set is known.
func ParseCredentialBinding(raw string) (CredentialBinding, error) {
	name, path, ok := strings.Cut(strings.TrimSpace(raw), ":")
	if !ok {
		return CredentialBinding{}, fmt.Errorf("systemd: credential must be name:/absolute/path")
	}
	name, path = strings.TrimSpace(name), strings.TrimSpace(path)
	if err := ValidateCredentialName(name); err != nil {
		return CredentialBinding{}, err
	}
	if err := ValidateUnitPath("LoadCredential", path); err != nil {
		return CredentialBinding{}, err
	}
	return CredentialBinding{Name: name, SourcePath: path}, nil
}

// HardeningMode selects the sandbox directives rendered for a unit.
type HardeningMode uint8

const (
	// HardeningDefault uses DefaultHardening except for TypeOneShot,
	// which receives no sandbox directives by default.
	HardeningDefault HardeningMode = iota
	// HardeningCustom uses only the supplied, nonempty Hardening options.
	HardeningCustom
	// HardeningDisabled omits sandbox directives.
	HardeningDisabled
)

// HardeningOptions configures standard systemd sandboxing directives.
type HardeningOptions struct {
	NoNewPrivileges       bool
	ProtectSystem         string // "strict", "full", "true", or ""
	ProtectHome           bool
	PrivateTmp            bool
	ProtectKernelTunables bool
	ProtectKernelModules  bool
	ProtectControlGroups  bool
	RestrictSUIDSGID      bool
	LockPersonality       bool
}

// DefaultHardening returns strict production-hardened sandbox defaults.
func DefaultHardening() HardeningOptions {
	return HardeningOptions{
		NoNewPrivileges:       true,
		ProtectSystem:         "strict",
		ProtectHome:           true,
		PrivateTmp:            true,
		ProtectKernelTunables: true,
		ProtectKernelModules:  true,
		ProtectControlGroups:  true,
		RestrictSUIDSGID:      true,
		LockPersonality:       true,
	}
}

// ServiceSpec describes a hardened Linux systemd unit. All fields are validated
// against directive injection prior to rendering. Durations must be nonnegative
// whole microseconds. Zero omits the corresponding directive.
type ServiceSpec struct {
	Name                string
	Description         string
	Documentation       string
	HeaderComments      []string
	DefaultDependencies *bool
	After               []string
	Wants               []string
	Before              []string
	ConditionPathExists []string
	Type                ServiceType // empty defaults to TypeSimple
	RemainAfterExit     bool
	User                string
	Group               string
	EnvironmentFiles    []EnvironmentFile
	ExecStartPre        []string
	ExecStart           string
	ExecReload          string // omitted when Type == TypeNotifyReload
	Restart             string
	RestartDelay        time.Duration
	StartTimeout        time.Duration
	StopTimeout         time.Duration
	WatchdogTimeout     time.Duration
	KillSignal          string
	LimitNOFILE         int
	UMask               string
	Dirs                ManagedDirs // independently requested systemd-managed directories
	ReadWritePaths      []string
	Credentials         []CredentialBinding
	Capabilities        []string
	HardeningMode       HardeningMode
	Hardening           HardeningOptions // set only for HardeningCustom
	WantedBy            string           // defaults to "multi-user.target"
}

var (
	serviceNameRe    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	unitNameRe       = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._@-]{0,127}$`)
	unixAccountRe    = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	capabilityRe     = regexp.MustCompile(`^CAP_[A-Z0-9_]+$`)
	umaskRe          = regexp.MustCompile(`^0[0-7]{3}$`)
	credentialNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
)

// ValidateServiceName accepts a service name with an optional .service suffix.
func ValidateServiceName(name string) error {
	clean := strings.TrimSuffix(strings.TrimSpace(name), ".service")
	if strings.HasSuffix(clean, ".service") || !serviceNameRe.MatchString(clean) || strings.Contains(clean, "..") {
		return fmt.Errorf("systemd: invalid service name %q", name)
	}
	return nil
}

// ValidateUnixAccount validates a Unix user or group name.
func ValidateUnixAccount(label, name string) error {
	if !unixAccountRe.MatchString(name) {
		return fmt.Errorf("systemd: invalid %s %q", label, name)
	}
	return nil
}

// ValidateUnitPath checks a canonical absolute Linux path, excluding the root.
// The same rules apply when rendering units on other operating systems.
func ValidateUnitPath(label, p string) error {
	if !path.IsAbs(p) {
		return fmt.Errorf("systemd: %s path %q must be an absolute path", label, p)
	}
	if p == "/" {
		return fmt.Errorf("systemd: %s path cannot be root directory /", label)
	}
	if strings.ContainsAny(p, "\r\n\t \"'$`\\;%") {
		return fmt.Errorf("systemd: %s path %q contains disallowed characters", label, p)
	}
	for i := range len(p) {
		if p[i] < 0x20 || p[i] == 0x7f {
			return fmt.Errorf("systemd: %s path %q contains control characters", label, p)
		}
	}
	if path.Clean(p) != p {
		return fmt.Errorf("systemd: %s path %q must be clean", label, p)
	}
	return nil
}

// ValidateUnitName validates a unit reference used in After=/Wants=/Before=/WantedBy=.
func ValidateUnitName(label, name string) error {
	if !unitNameRe.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("systemd: invalid %s unit name %q", label, name)
	}
	return nil
}

// ValidateCapability validates a Linux capability token such as CAP_NET_BIND_SERVICE.
func ValidateCapability(capName string) error {
	if !capabilityRe.MatchString(capName) {
		return fmt.Errorf("systemd: invalid capability %q", capName)
	}
	return nil
}

// ValidateUMask validates a four-digit octal umask such as 0027 or 0077.
func ValidateUMask(mask string) error {
	if !umaskRe.MatchString(mask) {
		return fmt.Errorf("systemd: invalid umask %q", mask)
	}
	return nil
}

// ValidateCredentialName validates a LoadCredential name exposed in $CREDENTIALS_DIRECTORY.
func ValidateCredentialName(name string) error {
	if !credentialNameRe.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("systemd: invalid credential name %q", name)
	}
	return nil
}

// ValidateExecLine verifies a single-line Exec* command starting with an absolute binary path.
func ValidateExecLine(label, line string) error {
	if line == "" {
		return fmt.Errorf("systemd: %s cannot be empty", label)
	}
	if err := validateSingleLineText(label, line); err != nil {
		return err
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return fmt.Errorf("systemd: %s cannot be blank", label)
	}
	bin := fields[0]
	if !path.IsAbs(bin) || bin == "/" || path.Clean(bin) != bin {
		return fmt.Errorf("systemd: %s executable %q must be a clean absolute path", label, bin)
	}
	return nil
}

func validateSingleLineText(label, s string) error {
	if strings.ContainsAny(s, "\r\n\x00") {
		return fmt.Errorf("systemd: %s contains disallowed newline or NUL", label)
	}
	// An unpaired trailing backslash joins the next directive to this one.
	s = strings.TrimSpace(s)
	if (len(s)-len(strings.TrimRight(s, "\\")))%2 != 0 {
		return fmt.Errorf("systemd: %s ends in a line continuation", label)
	}
	return nil
}

func (s ServiceSpec) normalized() ServiceSpec {
	s.Name = strings.TrimSpace(s.Name)
	s.Description = strings.TrimSpace(s.Description)
	s.Documentation = strings.TrimSpace(s.Documentation)
	if s.Type == "" {
		s.Type = TypeSimple
	}
	s.User = strings.TrimSpace(s.User)
	s.Group = strings.TrimSpace(s.Group)
	s.ExecStart = strings.TrimSpace(s.ExecStart)
	s.ExecReload = strings.TrimSpace(s.ExecReload)
	s.Restart = strings.TrimSpace(s.Restart)
	s.KillSignal = strings.TrimSpace(s.KillSignal)
	s.UMask = strings.TrimSpace(s.UMask)
	if strings.TrimSpace(s.WantedBy) == "" {
		s.WantedBy = "multi-user.target"
	} else {
		s.WantedBy = strings.TrimSpace(s.WantedBy)
	}
	return s
}

func unitFilename(name string) string {
	return strings.TrimSuffix(strings.TrimSpace(name), ".service") + ".service"
}

// UnitFilename returns "<name>.service" for the service spec.
func (s ServiceSpec) UnitFilename() string {
	return unitFilename(s.Name)
}

// Validate checks every field of ServiceSpec against injection and invalid directives.
func (s ServiceSpec) Validate() error {
	return s.normalized().validate()
}

func (s ServiceSpec) validate() error {
	if err := ValidateServiceName(s.Name); err != nil {
		return err
	}
	for _, comment := range s.HeaderComments {
		if err := validateSingleLineText("header comment", comment); err != nil {
			return err
		}
	}
	if err := validateSingleLineText("description", s.Description); err != nil {
		return err
	}
	if err := validateSingleLineText("documentation", s.Documentation); err != nil {
		return err
	}
	switch s.Type {
	case TypeSimple, TypeNotify, TypeNotifyReload, TypeOneShot:
	default:
		return fmt.Errorf("systemd: invalid service type %q", s.Type)
	}
	if s.User != "" {
		if err := ValidateUnixAccount("user", s.User); err != nil {
			return err
		}
	}
	if s.Group != "" {
		if err := ValidateUnixAccount("group", s.Group); err != nil {
			return err
		}
	}
	for _, u := range s.After {
		if err := ValidateUnitName("After", u); err != nil {
			return err
		}
	}
	for _, u := range s.Wants {
		if err := ValidateUnitName("Wants", u); err != nil {
			return err
		}
	}
	for _, u := range s.Before {
		if err := ValidateUnitName("Before", u); err != nil {
			return err
		}
	}
	for _, p := range s.ConditionPathExists {
		if err := ValidateUnitPath("ConditionPathExists", p); err != nil {
			return err
		}
	}
	for _, ef := range s.EnvironmentFiles {
		if err := ValidateUnitPath("EnvironmentFile", ef.Path); err != nil {
			return err
		}
	}
	for _, pre := range s.ExecStartPre {
		if err := ValidateExecLine("ExecStartPre", pre); err != nil {
			return err
		}
	}
	if err := ValidateExecLine("ExecStart", s.ExecStart); err != nil {
		return err
	}
	if s.Type != TypeNotifyReload && s.ExecReload != "" {
		if err := ValidateExecLine("ExecReload", s.ExecReload); err != nil {
			return err
		}
	}
	switch s.Restart {
	case "always", "on-success":
		if s.Type == TypeOneShot {
			return fmt.Errorf("systemd: Restart=%s is invalid for Type=oneshot", s.Restart)
		}
	case "", "no", "on-failure", "on-abnormal", "on-watchdog", "on-abort":
	default:
		return fmt.Errorf("systemd: invalid Restart policy %q", s.Restart)
	}
	if s.StartTimeout < 0 || s.RestartDelay < 0 || s.StopTimeout < 0 || s.WatchdogTimeout < 0 {
		return errors.New("systemd: durations must not be negative")
	}
	if s.StartTimeout%time.Microsecond != 0 || s.RestartDelay%time.Microsecond != 0 || s.StopTimeout%time.Microsecond != 0 || s.WatchdogTimeout%time.Microsecond != 0 {
		return errors.New("systemd: durations must be whole microseconds")
	}
	switch s.KillSignal {
	case "", "SIGTERM", "SIGINT", "SIGQUIT", "SIGHUP":
	default:
		return fmt.Errorf("systemd: invalid KillSignal %q", s.KillSignal)
	}
	if s.LimitNOFILE < 0 {
		return errors.New("systemd: LimitNOFILE must not be negative")
	}
	if s.UMask != "" {
		if err := ValidateUMask(s.UMask); err != nil {
			return err
		}
	}
	if err := s.Dirs.validate(); err != nil {
		return err
	}
	for _, rw := range s.ReadWritePaths {
		if err := ValidateUnitPath("ReadWritePaths", rw); err != nil {
			return err
		}
	}
	seenCred := make(map[string]struct{}, len(s.Credentials))
	for _, cred := range s.Credentials {
		if err := ValidateCredentialName(cred.Name); err != nil {
			return err
		}
		if _, dup := seenCred[cred.Name]; dup {
			return fmt.Errorf("systemd: duplicate credential name %q", cred.Name)
		}
		seenCred[cred.Name] = struct{}{}
		if err := ValidateUnitPath("LoadCredential", cred.SourcePath); err != nil {
			return err
		}
	}
	for _, c := range s.Capabilities {
		if err := ValidateCapability(c); err != nil {
			return err
		}
	}
	switch s.HardeningMode {
	case HardeningDefault, HardeningDisabled:
		if s.Hardening != (HardeningOptions{}) {
			return errors.New("systemd: hardening options require HardeningCustom")
		}
	case HardeningCustom:
		if s.Hardening == (HardeningOptions{}) {
			return errors.New("systemd: empty HardeningCustom options, use HardeningDisabled to omit sandboxing")
		}
		switch s.Hardening.ProtectSystem {
		case "", "strict", "full", "true":
		default:
			return fmt.Errorf("systemd: invalid ProtectSystem value %q", s.Hardening.ProtectSystem)
		}
	default:
		return fmt.Errorf("systemd: invalid hardening mode %d", s.HardeningMode)
	}
	return ValidateUnitName("WantedBy", s.WantedBy)
}
