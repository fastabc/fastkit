//go:build unix

package systemd

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDefaultDirectoryNeverBypassesFragmentIdentity(t *testing.T) {
	t.Parallel()
	fake := &fakeSystemctl{fragment: "/usr/lib/systemd/system/sample.service"}
	mgr := Manager{run: fake.run}
	dest := DefaultUnitDir + "/sample.service"
	got, err := mgr.activate(t.Context(), InstallResult{Path: dest, Written: true}, InstallOptions{Enable: true, Start: true})
	if err == nil || !got.Reloaded || got.Enabled || got.Started || !slices.Equal(fake.calls, []string{"daemon-reload", showSample}) {
		t.Fatalf("result=%+v err=%v calls=%v", got, err, fake.calls)
	}
	if err := mgr.checkFragment(t.Context(), dest); err == nil {
		t.Fatal("accepted conflicting default unit")
	}
}

func TestExplicitAdoptionAndOwnership(t *testing.T) {
	t.Parallel()
	for _, loaded := range []bool{false, true} {
		good := existingUnit(t)
		if err := os.WriteFile(good, []byte("unmanaged"), 0o644); err != nil {
			t.Fatal(err)
		}
		f := &fakeSystemctl{}
		if loaded {
			f.fragment = good
		}
		mgr := Manager{UnitDir: filepath.Dir(good), run: f.run}
		no, err := mgr.InstallRaw(t.Context(), "sample", "[Service]", InstallOptions{})
		if err == nil || no.Written || !slices.Equal(f.calls, []string{showSample}) {
			t.Fatalf("unexpected implicit adoption: %+v %v %v", no, err, f.calls)
		}
		if loaded {
			removed, err := mgr.Uninstall(t.Context(), "sample")
			if err == nil || removed.Stopped || removed.Removed {
				t.Fatalf("removed unowned unit: %+v %v", removed, err)
			}
		}
		ok, err := mgr.InstallRaw(t.Context(), "sample", "[Service]", InstallOptions{AdoptFragment: good})
		if err != nil || !ok.Written || !ok.Reloaded {
			t.Fatalf("explicit adopt failed: %+v %v", ok, err)
		}
	}
	vendor := existingUnit(t)
	alt := existingUnit(t)
	f := &fakeSystemctl{fragment: vendor}
	mgr := Manager{UnitDir: t.TempDir(), run: f.run}
	no, err := mgr.InstallRaw(t.Context(), "sample", "[Service]", InstallOptions{AdoptFragment: alt})
	if err == nil || no.Written {
		t.Fatalf("wrong vendor adopted: %+v %v", no, err)
	}
	yes, err := mgr.InstallRaw(t.Context(), "sample", "[Service]", InstallOptions{AdoptFragment: vendor, Enable: true})
	if err != nil || !yes.Enabled || !yes.Reloaded {
		t.Fatalf("explicit vendor override failed: %+v %v", yes, err)
	}
	assertOriginal(t, vendor)
}

func TestRejectNonRegularOrWritableUnitBeforeAction(t *testing.T) {
	t.Parallel()
	for _, typ := range []string{"symlink", "directory", "writable"} {
		t.Run(typ, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "sample.service")
			switch typ {
			case "symlink":
				if err := os.Symlink(existingUnit(t), p); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(p, 0o755); err != nil {
					t.Fatal(err)
				}
			case "writable":
				if err := os.WriteFile(p, []byte(markManaged("[Unit]")), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(p, 0o666); err != nil {
					t.Fatal(err)
				}
			}
			f := &fakeSystemctl{fragment: p}
			mgr := Manager{UnitDir: dir, run: f.run}
			if got, err := mgr.InstallRaw(t.Context(), "sample", "body", InstallOptions{}); err == nil || got.Written {
				t.Fatalf("install %+v %v", got, err)
			}
			if got, err := mgr.Uninstall(t.Context(), "sample"); err == nil || got.Removed {
				t.Fatalf("uninstall %+v %v", got, err)
			}
			if len(f.calls) != 0 {
				t.Fatal(f.calls)
			}
		})
	}
}

func TestUninstallExplicitReloadRetry(t *testing.T) {
	t.Parallel()
	dest := existingUnit(t)
	fake := &fakeSystemctl{fragment: dest, fail: "daemon-reload"}
	mgr := Manager{UnitDir: filepath.Dir(dest), run: fake.run}
	got, err := mgr.Uninstall(t.Context(), "sample")
	if !errors.Is(err, errCommand) || !got.Removed || got.Reloaded {
		t.Fatalf("result=%+v err=%v", got, err)
	}
	fake.fail = ""
	fake.calls = nil
	if err := mgr.Reload(t.Context()); err != nil || strings.Join(fake.calls, ";") != "daemon-reload" {
		t.Fatalf("retry err=%v calls=%v", err, fake.calls)
	}
}

func TestFragmentChangeAfterEnableOrStop(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"enable", "stop"} {
		t.Run(op, func(t *testing.T) {
			dest, foreign := existingUnit(t), existingUnit(t)
			f := &fakeSystemctl{fragment: dest}
			f.after = func(action string) {
				if action == op {
					f.fragment = foreign
				}
			}
			mgr := Manager{UnitDir: filepath.Dir(dest), run: f.run}
			if op == "enable" {
				result, err := mgr.InstallRaw(t.Context(), "sample", "[Unit]", InstallOptions{Enable: true, Start: true})
				if err == nil || !result.Enabled || result.Started {
					t.Fatalf("result=%+v error=%v", result, err)
				}
			} else {
				result, err := mgr.Uninstall(t.Context(), "sample")
				if err == nil || !result.Stopped || result.Disabled || result.Removed {
					t.Fatalf("result=%+v error=%v", result, err)
				}
				assertOriginal(t, dest)
			}
			if f.calls[len(f.calls)-1] != showSample {
				t.Fatalf("manager acted after mismatch: %v", f.calls)
			}
			assertOriginal(t, foreign)
		})
	}
}
