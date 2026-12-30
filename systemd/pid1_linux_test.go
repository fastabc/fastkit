//go:build linux

package systemd

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestHostedLinuxPID1Smoke is a real-manager test intended ONLY for disposable
// GitHub-hosted Linux CI VMs. Nothing runs unless the dedicated CI step opts in.
// All test units have unique names, run a no-op as nobody, and are removed on
// exit, including after partial failures. Never enable this on a deployment.
func TestHostedLinuxPID1Smoke(t *testing.T) {
	if os.Getenv("FASTKIT_SYSTEMD_PID1_TEST") != "1" {
		t.Skip("opt-in disposable GitHub-hosted Linux systemd smoke")
	}
	if os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" || os.Getenv("RUNNER_OS") != "Linux" || os.Geteuid() != 0 {
		t.Fatal("requires an explicitly opted-in, elevated GitHub-hosted Linux runner")
	}
	pid1, err := os.ReadFile("/proc/1/comm")
	if err != nil || strings.TrimSpace(string(pid1)) != "systemd" {
		t.Fatalf("requires systemd as Linux PID 1: %q, %v", pid1, err)
	}
	// A root-owned temporary directory outside the unit search path. It also
	// supplies a unique suffix to the units installed in the default directory.
	base, err := os.MkdirTemp("/var/lib", "fastkit-systemd-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(base); err != nil {
			t.Errorf("fixture cleanup: %v", err)
		}
	})
	verifyDir := filepath.Join(base, "verify")
	customDir := filepath.Join(base, "units")
	for _, dir := range []string{verifyDir, customDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, scenario := range []struct {
		name  string
		dir   string
		adopt bool
	}{
		{name: "default"},
		{name: "custom", dir: customDir},
		{name: "adopt", dir: customDir, adopt: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			mgr := Manager{UnitDir: scenario.dir}
			spec := ServiceSpec{
				Name:            filepath.Base(base) + "-" + scenario.name,
				Description:     "FastKit disposable CI smoke",
				Type:            TypeOneShot,
				RemainAfterExit: true,
				User:            "nobody",
				ExecStart:       "/usr/bin/true",
				StartTimeout:    10 * time.Second,
				StopTimeout:     10 * time.Second,
			}
			unit := spec.UnitFilename()
			dest, err := mgr.unitPath(spec.Name)
			if err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(DefaultUnitDir, unit)
			wants := filepath.Join(DefaultUnitDir, "multi-user.target.wants", unit)
			for _, path := range []string{dest, link, wants} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected existing path %s: %v", path, err)
				}
			}
			if actual, err := mgr.fragment(ctx, dest); err != nil || actual != "" {
				t.Fatalf("test unit already exists in manager: %q, %v", actual, err)
			}
			// Register cleanup only after proving this unique unit is absent.
			t.Cleanup(func() { cleanupHostedUnit(t, mgr, dest, link, wants) })
			body, err := Render(spec)
			if err != nil {
				t.Fatal(err)
			}
			verify := filepath.Join(verifyDir, unit)
			if err := os.WriteFile(verify, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.CommandContext(ctx, "systemd-analyze", "verify", verify).CombinedOutput(); err != nil {
				t.Fatalf("systemd-analyze verify: %v: %s", err, out)
			}
			opts := InstallOptions{Enable: true, Start: true}
			if scenario.adopt {
				// A pre-existing, unmarked unit belongs to this fixture, not to a
				// real service. Ensure both replacement and removal first refuse.
				if err := os.WriteFile(dest, []byte(strings.TrimPrefix(body, managedMarker)), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := mgr.command(ctx, "link", dest); err != nil {
					t.Fatal(err)
				}
				if err := mgr.Reload(ctx); err != nil {
					t.Fatal(err)
				}
				if err := mgr.checkFragment(ctx, dest); err != nil {
					t.Fatal(err)
				}
				if got, err := mgr.Install(ctx, spec, opts); err == nil || got.Written || got.Enabled || got.Started {
					t.Fatalf("implicit adoption result %+v error %v", got, err)
				}
				if got, err := mgr.Uninstall(ctx, spec.Name); err == nil || got.Stopped || got.Removed {
					t.Fatalf("unmanaged removal result %+v error %v", got, err)
				}
				opts.AdoptFragment = dest
			}
			got, err := mgr.Install(ctx, spec, opts)
			if err != nil || !got.Written || !got.Reloaded || !got.Enabled || !got.Started || got.Linked != (scenario.dir != "") {
				t.Fatalf("install result %+v error %v", got, err)
			}
			if err := mgr.checkFragment(ctx, dest); err != nil {
				t.Fatal(err)
			}
			for _, verb := range []string{"is-active", "is-enabled"} {
				if err := mgr.command(ctx, verb, "--quiet", unit); err != nil {
					t.Fatal(err)
				}
			}
			if !sameFragment(wants, dest) {
				t.Fatalf("enable did not link %s to %s", wants, dest)
			}
			if err := mgr.WriteStatus(ctx, spec.Name, nil, nil); err != nil {
				t.Fatal(err)
			}
			removed, err := mgr.Uninstall(ctx, spec.Name)
			if err != nil || !removed.Stopped || !removed.Disabled || !removed.Removed || !removed.Reloaded {
				t.Fatalf("uninstall result %+v error %v", removed, err)
			}
			for _, path := range []string{dest, link, wants} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("leftover unit path %s: %v", path, err)
				}
			}
			if actual, err := mgr.fragment(ctx, dest); err != nil || actual != "" {
				t.Fatalf("unit still loaded after uninstall: %q, %v", actual, err)
			}
		})
	}
}

// Cleanup does not depend on Manager.Uninstall succeeding (e.g. an unmarked
// fixture before explicit adoption). It refuses to act on a different loaded
// fragment. The unique fixture names and owned directory are verified above.
func cleanupHostedUnit(t *testing.T, mgr Manager, dest, link, wants string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	actual, err := mgr.fragment(ctx, dest)
	if err != nil || (actual != "" && !sameFragment(actual, dest)) {
		t.Errorf("refusing cleanup of unexpected fragment %q: %v", actual, err)
		return
	}
	if actual != "" {
		unit := filepath.Base(dest)
		for _, verb := range []string{"stop", "disable"} {
			if err := mgr.command(ctx, verb, unit); err != nil {
				t.Errorf("fixture cleanup: %v", err)
			}
		}
	}
	// Remove only our fixture's exact links if a failed command or reload
	// prevented normal disabling. Keep the source present while checking.
	for _, path := range []string{wants, link} {
		if path == dest {
			continue
		}
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 && sameFragment(path, dest) {
			if err := os.Remove(path); err != nil {
				t.Errorf("remove fixture link: %v", err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("unexpected fixture link %s: %v", path, err)
		}
	}
	if err := os.Remove(dest); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Errorf("remove fixture path: %v", err)
	}
	if err := mgr.Reload(ctx); err != nil {
		t.Errorf("fixture reload: %v", err)
	}
}
