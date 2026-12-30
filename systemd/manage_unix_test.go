//go:build unix

package systemd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type fakeSystemctl struct {
	calls    []string
	fragment string
	fail     string
	after    func(string)
}

var errCommand = errors.New("systemctl failed")

func (f *fakeSystemctl) run(_ context.Context, stdout, stderr io.Writer, args ...string) error {
	f.calls = append(f.calls, strings.Join(args, " "))
	if f.fail == args[0] {
		_, _ = io.WriteString(stderr, "bus unavailable")
		return errCommand
	}
	if f.after != nil {
		defer f.after(args[0])
	}
	switch args[0] {
	case "show":
		_, _ = io.WriteString(stderr, "unrelated warning\n")
		_, err := io.WriteString(stdout, f.fragment+"\n")
		return err
	case "enable", "link":
		if filepath.IsAbs(args[1]) {
			f.fragment = args[1]
		}
	case "status":
		if stdout != nil {
			if _, err := io.WriteString(stdout, "active (running)\n"); err != nil {
				return err
			}
		}
		if stderr != nil {
			_, err := io.WriteString(stderr, "warning\n")
			return err
		}
	}
	return nil
}

const showSample = "show --property=FragmentPath --value sample.service"

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestInstallStatusUninstallLifecycle(t *testing.T) {
	t.Parallel()
	f := &fakeSystemctl{}
	mgr := Manager{UnitDir: t.TempDir(), run: f.run}
	path := filepath.Join(mgr.UnitDir, "sample.service")
	spec := ServiceSpec{Name: "sample.service", Type: TypeNotify, ExecStart: "/usr/local/bin/demo serve"}
	result, err := mgr.Install(t.Context(), spec, InstallOptions{Enable: true, Start: true})
	if err != nil || result != (InstallResult{Path: path, Written: true, Linked: true, Enabled: true, Reloaded: true, Started: true}) {
		t.Fatalf("install: %+v %v", result, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("stat: %v %v", info, err)
	}
	body, err := os.ReadFile(path)
	want, renderErr := Render(spec)
	if err != nil || renderErr != nil || string(body) != want {
		t.Fatalf("file = %q, %v, %v", body, err, renderErr)
	}
	var out, stderr bytes.Buffer
	if err := mgr.WriteStatus(t.Context(), "sample", &out, &stderr); err != nil || out.String() != "active (running)\n" || stderr.String() != "warning\n" {
		t.Fatalf("status: %q %q %v", out.String(), stderr.String(), err)
	}
	removed, err := mgr.Uninstall(t.Context(), "sample")
	if err != nil || removed != (UninstallResult{Path: path, Stopped: true, Disabled: true, Removed: true, Reloaded: true}) {
		t.Fatalf("uninstall: %+v %v", removed, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("still present: %v", err)
	}
	again, err := mgr.Uninstall(t.Context(), "sample.service")
	if err != nil || again != (UninstallResult{Path: path}) {
		t.Fatalf("repeat: %+v %v", again, err)
	}
	wantCalls := []string{showSample, "link " + path, "daemon-reload", showSample, "enable " + path, showSample, "start sample.service", showSample, "status --no-pager sample.service", showSample, "stop sample.service", showSample, "disable sample.service", "daemon-reload"}
	if !slices.Equal(f.calls, wantCalls) {
		t.Fatalf("calls=%v want=%v", f.calls, wantCalls)
	}
}

func TestWriteStatusErrors(t *testing.T) {
	t.Parallel()
	dest := existingUnit(t)
	f := &fakeSystemctl{fragment: dest}
	mgr := Manager{UnitDir: filepath.Dir(dest), run: f.run}
	for _, writers := range [][2]io.Writer{{brokenWriter{}, nil}, {nil, brokenWriter{}}} {
		if err := mgr.WriteStatus(t.Context(), "sample", writers[0], writers[1]); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := mgr.WriteStatus(ctx, "sample", nil, nil); !errors.Is(err, context.Canceled) || len(f.calls) != 4 {
		t.Fatalf("%v %v", err, f.calls)
	}
}

func existingUnit(t *testing.T) string {
	t.Helper()
	dest := filepath.Join(t.TempDir(), "sample.service")
	if err := os.WriteFile(dest, []byte(markManaged("original")), 0o644); err != nil {
		t.Fatal(err)
	}
	return dest
}

func assertOriginal(t *testing.T, dest string) {
	t.Helper()
	if b, err := os.ReadFile(dest); err != nil || string(b) != markManaged("original") {
		t.Fatalf("unit changed: %q %v", b, err)
	}
}

func TestUninstallPartialResult(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"show", "stop", "disable", "daemon-reload"} {
		t.Run(op, func(t *testing.T) {
			path := existingUnit(t)
			f := &fakeSystemctl{fragment: path, fail: op}
			mgr := Manager{UnitDir: filepath.Dir(path), run: f.run}
			got, err := mgr.Uninstall(t.Context(), "sample")
			removed := op == "daemon-reload"
			want := UninstallResult{Path: path, Stopped: op == "disable" || removed, Disabled: removed, Removed: removed}
			if got != want || !errors.Is(err, errCommand) || !strings.Contains(err.Error(), "bus unavailable") || !strings.Contains(err.Error(), op) {
				t.Fatalf("got %+v %v", got, err)
			}
			if !removed {
				assertOriginal(t, path)
			} else if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		})
	}
}

func TestCancelledManagement(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"install", "uninstall", "create_dir", "show", "stop", "disable", "link"} {
		t.Run(op, func(t *testing.T) {
			path := existingUnit(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := &fakeSystemctl{fragment: path, after: func(action string) {
				if action == op {
					cancel()
				}
			}}
			mgr := Manager{UnitDir: filepath.Dir(path), run: f.run}
			if op == "install" || op == "uninstall" || op == "create_dir" {
				cancel()
			}
			var err error
			switch op {
			case "uninstall", "stop", "disable":
				var result UninstallResult
				result, err = mgr.Uninstall(ctx, "sample")
				if result.Stopped != (op != "uninstall") || result.Disabled != (op == "disable") || result.Removed {
					t.Fatalf("%+v", result)
				}
			default:
				if op == "create_dir" {
					mgr.UnitDir = filepath.Join(mgr.UnitDir, "absent")
				}
				var result InstallResult
				result, err = mgr.InstallRaw(ctx, "sample", "updated", InstallOptions{})
				if result.Written != (op == "link") || result.Linked != (op == "link") || result.Reloaded {
					t.Fatalf("%+v", result)
				}
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error=%v", err)
			}
			if op != "link" {
				assertOriginal(t, path)
			}
			if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 {
				t.Fatalf("entries=%v err=%v", entries, err)
			}
			if (op == "install" || op == "uninstall" || op == "create_dir") && len(f.calls) != 0 {
				t.Fatal(f.calls)
			}
		})
	}
}

func TestCustomUnitDirectoryConflicts(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"install", "start", "status", "uninstall", "missing_fragment"} {
		t.Run(op, func(t *testing.T) {
			dest, other := existingUnit(t), existingUnit(t)
			f := &fakeSystemctl{fragment: other}
			if op == "missing_fragment" {
				f.fragment = ""
			}
			if op == "start" {
				f.fragment = ""
				f.after = func(action string) {
					if action == "daemon-reload" {
						f.fragment = other
					}
				}
			}
			mgr := Manager{UnitDir: filepath.Dir(dest), run: f.run}
			var err error
			switch op {
			case "install", "start":
				_, err = mgr.InstallRaw(t.Context(), "sample", "updated", InstallOptions{Start: true})
			case "status":
				err = mgr.WriteStatus(t.Context(), "sample", nil, nil)
			default:
				_, err = mgr.Uninstall(t.Context(), "sample")
			}
			if err == nil || !strings.Contains(err.Error(), "FragmentPath") {
				t.Fatalf("error=%v", err)
			}
			want := []string{showSample}
			if op == "start" {
				want = append(want, "link "+dest, "daemon-reload", showSample)
			} else {
				assertOriginal(t, dest)
			}
			if !slices.Equal(f.calls, want) {
				t.Fatalf("commands=%v want=%v", f.calls, want)
			}
			assertOriginal(t, other)
		})
	}
}

func TestInstallCustomLinkAndPartialResult(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"link", "enable", "daemon-reload", "start", "success"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			dest := filepath.Join(dir, "sample.service")
			link := filepath.Join(t.TempDir(), "sample.service")
			if err := os.Symlink(dest, link); err != nil {
				t.Fatal(err)
			}
			f := &fakeSystemctl{fail: op}
			f.after = func(action string) {
				if action == "daemon-reload" {
					f.fragment = link
				}
			}
			mgr := Manager{UnitDir: dir, run: f.run}
			enable := op == "enable" || op == "daemon-reload"
			got, err := mgr.InstallRaw(t.Context(), "sample", "updated", InstallOptions{Enable: enable, Start: true})
			var wantErr error
			if op != "success" {
				wantErr = errCommand
			}
			want := InstallResult{Path: dest, Written: true, Linked: op != "link", Enabled: false, Reloaded: op == "enable" || op == "start" || op == "success", Started: op == "success"}
			if got != want || !errors.Is(err, wantErr) {
				t.Fatalf("got %+v, %v", got, err)
			}
			if b, err := os.ReadFile(dest); err != nil || string(b) != markManaged("updated") {
				t.Fatalf("on disk = %q, %v", b, err)
			}
		})
	}
}

func TestDefaultUnitActivation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		enable, start bool
		fail          string
		want          []string
	}{
		{"write", false, false, "", []string{"daemon-reload", showSample}},
		{"enable", true, false, "", []string{"daemon-reload", showSample, "enable sample.service"}},
		{"start", false, true, "", []string{"daemon-reload", showSample, "start sample.service"}},
		{"both", true, true, "", []string{"daemon-reload", showSample, "enable sample.service", showSample, "start sample.service"}},
		{"enable failure", true, true, "enable", []string{"daemon-reload", showSample, "enable sample.service"}},
		{"start failure", true, true, "start", []string{"daemon-reload", showSample, "enable sample.service", showSample, "start sample.service"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSystemctl{fail: tc.fail, fragment: DefaultUnitDir + "/sample.service"}
			mgr := Manager{run: f.run}
			dest, err := mgr.unitPath("sample.service")
			if err != nil || dest != DefaultUnitDir+"/sample.service" {
				t.Fatalf("path=%q err=%v", dest, err)
			}
			got, err := mgr.activate(t.Context(), InstallResult{Path: dest, Written: true}, InstallOptions{Enable: tc.enable, Start: tc.start})
			if (err != nil) != (tc.fail != "") || !slices.Equal(f.calls, tc.want) || got.Enabled != (tc.enable && tc.fail != "enable") || got.Started != (tc.start && tc.fail == "") || !got.Reloaded || got.Linked {
				t.Fatalf("got=%+v calls=%v err=%v", got, f.calls, err)
			}
		})
	}
}
