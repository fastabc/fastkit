package systemd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/fastabc/fastkit/fsx"
)

// A marker is administrative provenance, not authentication. Manager requires
// trusted, stable directories and verifies regular-file ownership and mode.
const managedMarker = "# Managed by FastKit systemd.Manager\n"

func markManaged(body string) string {
	if strings.HasPrefix(body, managedMarker) {
		return body
	}
	return managedMarker + body
}

func inspectUnit(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("systemd: %s must be a regular unit file, not group/world writable", path)
	}
	if err := fsx.CheckOwner(info, fsx.OwnerCurrentUserOrRoot); err != nil {
		return nil, fmt.Errorf("systemd: check owner of %s: %w", path, err)
	}
	return info, nil
}

func hasManagementMarker(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	var b [len(managedMarker)]byte
	_, err = io.ReadFull(f, b[:])
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false, nil
	}
	return string(b[:]) == managedMarker, err
}

func (m Manager) fragment(ctx context.Context, dest string) (string, error) {
	unit := filepath.Base(dest)
	var out, stderr bytes.Buffer
	err := m.systemctl(ctx, &out, &stderr, "show", "--property=FragmentPath", "--value", unit)
	path := strings.TrimSpace(out.String())
	if err != nil {
		// systemctl may report LSB EXIT_UNKNOWN for a unit with no fragment.
		var exit interface{ ExitCode() int }
		if path == "" && errors.As(err, &exit) && exit.ExitCode() == 4 {
			return "", nil
		}
		return "", fmt.Errorf("systemd: systemctl show %s failed: %w: %s", unit, err, strings.TrimSpace(stderr.String()))
	}
	return path, nil
}

func sameFragment(a, b string) bool {
	if !filepath.IsAbs(a) || !filepath.IsAbs(b) {
		return false
	}
	if a == b {
		return true
	}
	// A manager may report the unit-search-path link instead of its target.
	aa, ae := filepath.EvalSymlinks(a)
	bb, be := filepath.EvalSymlinks(b)
	return ae == nil && be == nil && aa == bb
}

func fragmentMismatch(dest, actual string) error {
	return fmt.Errorf("systemd: %s has FragmentPath %q, expected %q", filepath.Base(dest), actual, dest)
}

func (m Manager) checkFragment(ctx context.Context, dest string) error {
	actual, err := m.fragment(ctx, dest)
	if err != nil {
		return err
	}
	if !sameFragment(actual, dest) {
		return fragmentMismatch(dest, actual)
	}
	return nil
}

func (m Manager) preflightInstall(ctx context.Context, dest, adopt string) error {
	_, err := inspectUnit(dest)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if adopt != "" {
		if err := ValidateUnitPath("adopt-fragment", adopt); err != nil {
			return err
		}
		if _, err := inspectUnit(adopt); err != nil {
			return fmt.Errorf("systemd: adopt %s: %w", adopt, err)
		}
	}
	actual, err := m.fragment(ctx, dest)
	if err != nil {
		return err
	}
	if actual != "" && !sameFragment(actual, dest) {
		// Only an explicitly named trusted vendor fragment can be overridden,
		// and only if doing so cannot also clobber a second local file.
		if exists || !sameFragment(actual, adopt) {
			return fragmentMismatch(dest, actual)
		}
		return nil
	}
	if adopt != "" && !sameFragment(adopt, dest) {
		return fragmentMismatch(adopt, actual)
	}
	if !exists {
		if actual != "" {
			return fmt.Errorf("systemd: %s still loaded but destination is missing; reload before installing", dest)
		}
		return nil
	}
	marked, err := hasManagementMarker(dest)
	if err != nil {
		return err
	}
	if marked || sameFragment(adopt, dest) {
		return nil
	}
	return fmt.Errorf("systemd: %s is not a managed unit; explicit AdoptFragment required", dest)
}
