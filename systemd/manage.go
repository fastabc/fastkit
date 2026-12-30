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
// DefaultUnitDir. For a custom UnitDir, the loaded FragmentPath must match.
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
}

// InstallResult records completed steps, including on error. Path is the
// resolved destination. Written indicates atomic replacement, not durability.
// Linked means an absolute-path link or enable command succeeded for a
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
// file is already absent, only Path is set and no commands are run.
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

// A custom directory need not be on systemd's search path. Only a new
// installation may proceed without a fragment already bound to this name.
func (m Manager) checkFragment(ctx context.Context, dest string, installing bool) error {
	if filepath.Dir(dest) == DefaultUnitDir {
		return nil
	}
	unit := filepath.Base(dest)
	var out, stderr bytes.Buffer
	err := m.systemctl(ctx, &out, &stderr, "show", "--property=FragmentPath", "--value", unit)
	if err != nil {
		return fmt.Errorf("systemd: systemctl show %s failed: %w: %s", unit, err, strings.TrimSpace(stderr.String()))
	}
	fragment := strings.TrimSpace(out.String())
	if fragment == dest || (installing && fragment == "") {
		return nil
	}
	// systemd may report a link in its search path or the resolved target.
	if filepath.IsAbs(fragment) {
		actual, aerr := filepath.EvalSymlinks(fragment)
		expected, eerr := filepath.EvalSymlinks(dest)
		if aerr == nil && eerr == nil && actual == expected {
			return nil
		}
	}
	return fmt.Errorf("systemd: %s has FragmentPath %q, expected %q", unit, fragment, dest)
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
// body without validating its contents. Later failures do not undo earlier steps.
func (m Manager) InstallRaw(ctx context.Context, name, body string, opts InstallOptions) (InstallResult, error) {
	dest, err := m.unitPath(name)
	result := InstallResult{Path: dest}
	if err != nil {
		return result, err
	}
	if err := m.checkFragment(ctx, dest, true); err != nil {
		return result, err
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	staged, err := fsx.StageFileAtomic(dest, []byte(body), fsx.WriteOptions{Perm: 0o644, SyncFile: true})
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
		action := "link"
		if opts.Enable {
			action = "enable"
		}
		if err := m.command(ctx, action, result.Path); err != nil {
			return result, err
		}
		result.Linked = true
		result.Enabled = opts.Enable
	}
	if err := m.command(ctx, "daemon-reload"); err != nil {
		return result, err
	}
	result.Reloaded = true
	if custom {
		if err := m.checkFragment(ctx, result.Path, false); err != nil {
			return result, err
		}
	} else if opts.Enable {
		if err := m.command(ctx, "enable", unit); err != nil {
			return result, err
		}
		result.Enabled = true
	}
	if opts.Start {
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
	if _, err := os.Lstat(dest); errors.Is(err, os.ErrNotExist) {
		return result, nil
	} else if err != nil {
		return result, fmt.Errorf("systemd: inspect %s: %w", dest, err)
	}
	if err := m.checkFragment(ctx, dest, false); err != nil {
		return result, err
	}
	unit := filepath.Base(dest)
	if err := m.command(ctx, "stop", unit); err != nil {
		return result, err
	}
	result.Stopped = true
	if err := m.command(ctx, "disable", unit); err != nil {
		return result, err
	}
	result.Disabled = true
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := os.Remove(dest); err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, fmt.Errorf("systemd: remove %s: %w", dest, err)
	} else if err == nil {
		result.Removed = true
	}
	if err := m.command(ctx, "daemon-reload"); err != nil {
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
	if err := m.checkFragment(ctx, dest, false); err != nil {
		return err
	}
	return m.systemctl(ctx, stdout, stderr, "status", "--no-pager", filepath.Base(dest))
}
