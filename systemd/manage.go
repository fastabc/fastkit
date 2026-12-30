package systemd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/fastabc/fastkit/fsx"
)

// Manager manages live Linux units using systemctl. The zero value uses
// DefaultUnitDir. Live actions require the resolved FragmentPath to match.
// Serialize changes to the same unit and keep its directory trusted and stable.
type Manager struct {
	UnitDir string
	run     func(context.Context, io.Writer, io.Writer, ...string) error
}

// InstallOptions selects additional steps after writing the unit.
// Enable configures startup at boot. Start starts the unit now.
type InstallOptions struct {
	Enable bool
	Start  bool
	// AdoptFragment opts in to replacing an existing unmarked unit or
	// overriding a different loaded fragment. Specify the exact, canonical
	// absolute source path, not a boolean or a unit name. Never overwrites
	// an unrelated file already present at a second destination.
	AdoptFragment string
}

// InstallResult records completed steps, including on error. Path is the
// resolved destination. Written indicates atomic replacement, not durability.
// Linked means an absolute-path link command succeeded for a
// custom directory. Reloaded records the explicit daemon-reload.
type InstallResult struct {
	Path     string
	Written  bool
	Linked   bool
	Reloaded bool
	Enabled  bool
	Started  bool
}

// UninstallResult records completed steps, including on error. If the unit
// file is already absent, only Path is set and no commands are run. Call
// Manager.Reload to retry a failed reload after a successful removal.
type UninstallResult struct {
	Path     string
	Stopped  bool
	Disabled bool
	Removed  bool
	Reloaded bool
}

func (m Manager) unitPath(name string) (string, error) {
	if runtime.GOOS != "linux" && m.run == nil {
		return "", ErrUnsupportedOS
	}
	if err := ValidateServiceName(name); err != nil {
		return "", err
	}
	dir := m.UnitDir
	if dir == "" {
		dir = DefaultUnitDir
	}
	if err := ValidateUnitPath("unit-dir", dir); err != nil {
		return "", err
	}
	return filepath.Join(dir, unitFilename(name)), nil
}

func (m Manager) systemctl(ctx context.Context, out, stderr io.Writer, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.run != nil {
		return m.run(ctx, out, stderr, args...)
	}
	cmd := exec.CommandContext(ctx, "systemctl", args...)
	cmd.Stdout, cmd.Stderr = out, stderr
	err := cmd.Run()
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (m Manager) command(ctx context.Context, args ...string) error {
	var output bytes.Buffer
	if err := m.systemctl(ctx, &output, &output, args...); err != nil {
		return fmt.Errorf("systemd: systemctl %s failed: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(output.String()))
	}
	return nil
}

// Reload asks the system manager to reload unit files, without enabling or
// restarting services. Use this explicit recovery step when removal succeeded
// but the following daemon-reload failed. It is safe to retry.
func (m Manager) Reload(ctx context.Context) error {
	if runtime.GOOS != "linux" && m.run == nil {
		return ErrUnsupportedOS
	}
	return m.command(ctx, "daemon-reload")
}

// Install validates and renders spec before calling InstallRaw.
func (m Manager) Install(ctx context.Context, spec ServiceSpec, opts InstallOptions) (InstallResult, error) {
	body, err := Render(spec)
	if err != nil {
		return InstallResult{}, err
	}
	return m.InstallRaw(ctx, spec.Name, body, opts)
}

// InstallRaw atomically replaces the unit file with a trusted, pre-rendered
// body with a management comment, without validating the unit directives.
// Later failures do not undo earlier steps.
func (m Manager) InstallRaw(ctx context.Context, name, body string, opts InstallOptions) (InstallResult, error) {
	dest, err := m.unitPath(name)
	result := InstallResult{Path: dest}
	if err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := m.preflightInstall(ctx, dest, opts.AdoptFragment); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	staged, err := fsx.StageFileAtomic(dest, []byte(markManaged(body)), fsx.WriteOptions{Perm: 0o644, SyncFile: true})
	if err != nil {
		return result, fmt.Errorf("systemd: stage %s: %w", dest, err)
	}
	defer staged.Discard()
	if err := ctx.Err(); err != nil {
		return result, err
	}
	write, err := staged.Commit()
	result.Written = write.Renamed
	if err != nil {
		return result, fmt.Errorf("systemd: write %s: %w", dest, err)
	}
	return m.activate(ctx, result, opts)
}

func (m Manager) activate(ctx context.Context, result InstallResult, opts InstallOptions) (InstallResult, error) {
	unit := filepath.Base(result.Path)
	custom := filepath.Dir(result.Path) != DefaultUnitDir
	if custom {
		if err := m.command(ctx, "link", result.Path); err != nil {
			return result, err
		}
		result.Linked = true
	}
	if err := m.Reload(ctx); err != nil {
		return result, err
	}
	result.Reloaded = true
	if err := m.checkFragment(ctx, result.Path); err != nil {
		return result, err
	}
	if opts.Enable {
		// Pass the source path to enable for linked units. Some systemd
		// versions refuse to enable a link by basename. Identity was
		// verified *before* this mutating operation.
		arg := unit
		if custom {
			arg = result.Path
		}
		if err := m.command(ctx, "enable", arg); err != nil {
			return result, err
		}
		result.Enabled = true
	}
	if opts.Start {
		// enable can itself reload the manager, so verify again before start.
		if opts.Enable {
			if err := m.checkFragment(ctx, result.Path); err != nil {
				return result, err
			}
		}
		if err := m.command(ctx, "start", unit); err != nil {
			return result, err
		}
		result.Started = true
	}
	return result, nil
}

// Uninstall stops and disables the service before removing its unit file
// and reloading systemd. Stop or disable failures leave the file in place.
func (m Manager) Uninstall(ctx context.Context, name string) (UninstallResult, error) {
	dest, err := m.unitPath(name)
	result := UninstallResult{Path: dest}
	if err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	info, err := inspectUnit(dest)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	} else if err != nil {
		return result, fmt.Errorf("systemd: inspect %s: %w", dest, err)
	}
	if err := m.checkFragment(ctx, dest); err != nil {
		return result, err
	}
	marked, err := hasManagementMarker(dest)
	if err != nil {
		return result, err
	}
	if !marked {
		return result, fmt.Errorf("systemd: %s is not a managed unit; refusing removal", dest)
	}
	unit := filepath.Base(dest)
	if err := m.command(ctx, "stop", unit); err != nil {
		return result, err
	}
	result.Stopped = true
	if err := m.checkFragment(ctx, dest); err != nil {
		return result, err
	}
	if err := m.command(ctx, "disable", unit); err != nil {
		return result, err
	}
	result.Disabled = true
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if current, err := inspectUnit(dest); err != nil || !os.SameFile(info, current) {
		return result, fmt.Errorf("systemd: %s changed before removal", dest)
	}
	if err := os.Remove(dest); err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, fmt.Errorf("systemd: remove %s: %w", dest, err)
	} else if err == nil {
		result.Removed = true
	}
	if err := m.Reload(ctx); err != nil {
		return result, err
	}
	result.Reloaded = true
	return result, nil
}

// WriteStatus streams systemctl status --no-pager to the supplied writers.
// A nil writer discards that stream. Inactive services can return a nonzero
// exit status even after writing status information.
func (m Manager) WriteStatus(ctx context.Context, name string, stdout, stderr io.Writer) error {
	dest, err := m.unitPath(name)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := inspectUnit(dest); err != nil {
		return fmt.Errorf("systemd: inspect %s: %w", dest, err)
	}
	if err := m.checkFragment(ctx, dest); err != nil {
		return err
	}
	return m.systemctl(ctx, stdout, stderr, "status", "--no-pager", filepath.Base(dest))
}
