package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"
)

func TestNotifyFormattingAndSanitization(t *testing.T) {
	t.Parallel()
	if got := sanitizeNotifyStatus("ok\r\nExecStart=/bin/sh"); got != "ok  ExecStart=/bin/sh" {
		t.Fatalf("sanitizeNotifyStatus = %q", got)
	}
	long := strings.Repeat("a", 300)
	if got := sanitizeNotifyStatus(long); len(got) != maxNotifyStatusLen {
		t.Fatalf("len(sanitizeNotifyStatus(long)) = %d, want %d", len(got), maxNotifyStatusLen)
	}
	if got := formatNotifyReady("profile=general"); got != "READY=1\nSTATUS=profile=general" {
		t.Fatalf("formatNotifyReady = %q", got)
	}
	if got := formatNotifyReady(""); got != "READY=1" {
		t.Fatalf("formatNotifyReady(empty) = %q", got)
	}
	if got := formatNotifyReloading(123456, "reloading"); got != "RELOADING=1\nMONOTONIC_USEC=123456\nSTATUS=reloading" {
		t.Fatalf("formatNotifyReloading = %q", got)
	}
	if got := formatNotifyStopping("draining"); got != "STOPPING=1\nSTATUS=draining" {
		t.Fatalf("formatNotifyStopping = %q", got)
	}
	if got := formatNotifyStatus("listening"); got != "STATUS=listening" {
		t.Fatalf("formatNotifyStatus = %q", got)
	}
}

func TestParseWatchdogTimeout(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		rawUsec string
		rawPID  string
		selfPID int
		want    time.Duration
	}{
		{"valid_no_pid", "30000000", "", 42, 30 * time.Second},
		{"valid_matching_pid", "1500000", "42", 42, 1500 * time.Millisecond},
		{"mismatched_pid", "30000000", "99", 42, 0},
		{"invalid_pid", "30000000", "abc", 42, 0},
		{"empty", "", "", 42, 0},
		{"zero", "0", "", 42, 0},
		{"negative", "-5", "", 42, 0},
		{"overflow", "9223372036854776", "", 42, 0},
		{"bad_usec", "notanint", "", 42, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseWatchdogTimeout(tc.rawUsec, tc.rawPID, tc.selfPID); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveCredentialPath(t *testing.T) {
	dir := t.TempDir()
	if got, ok := resolveCredentialPath(dir, "redis_url"); !ok || got != filepath.Join(dir, "redis_url") {
		t.Fatalf("valid credential = (%q, %v)", got, ok)
	}
	for _, tc := range []struct {
		dir, name string
	}{
		{"", "redis_url"},
		{"relative/dir", "redis_url"},
		{dir, ""},
		{dir, "."},
		{dir, ".."},
		{dir, "../secret"},
		{dir, "a/b"},
		{dir, `a\b`},
		{dir, "bad\nname"},
	} {
		if got, ok := resolveCredentialPath(tc.dir, tc.name); ok || got != "" {
			t.Errorf("resolveCredentialPath(%q, %q) = (%q, %v), want (\"\", false)", tc.dir, tc.name, got, ok)
		}
	}
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	if got, ok := CredentialPath("db_url"); !ok || got != filepath.Join(dir, "db_url") {
		t.Fatalf("CredentialPath = (%q, %v)", got, ok)
	}
}

func TestReadCredential(t *testing.T) {
	t.Run("unavailable_unset_or_relative", func(t *testing.T) {
		t.Setenv("CREDENTIALS_DIRECTORY", "")
		if _, err := ReadCredential("token", 1024); !errors.Is(err, ErrCredentialsUnavailable) {
			t.Fatalf("unset err = %v, want ErrCredentialsUnavailable", err)
		}
		t.Setenv("CREDENTIALS_DIRECTORY", "relative/path")
		if _, err := ReadCredential("token", 1024); !errors.Is(err, ErrCredentialsUnavailable) {
			t.Fatalf("relative err = %v, want ErrCredentialsUnavailable", err)
		}
	})

	dir := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", dir)

	t.Run("valid_modes_preserve_raw_bytes", func(t *testing.T) {
		want := []byte("  secret-token-value\n")
		for _, tc := range []struct {
			name string
			mode os.FileMode
		}{
			{"mode_0400", 0o400},
			{"mode_0440", 0o440},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := filepath.Join(dir, tc.name)
				if err := os.WriteFile(p, want, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(p, tc.mode); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
				got, err := ReadCredential(tc.name, 0)
				if err != nil {
					t.Fatalf("ReadCredential(%q) error = %v", tc.name, err)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("ReadCredential(%q) = %q, want %q", tc.name, got, want)
				}
			})
		}
	})

	t.Run("invalid_names_rejected", func(t *testing.T) {
		for _, name := range []string{"", ".", "..", "../escape", "a/b", `a\b`, "bad\nname"} {
			if _, err := ReadCredential(name, 1024); err == nil || errors.Is(err, ErrCredentialsUnavailable) {
				t.Errorf("ReadCredential(%q) err = %v, want invalid name error", name, err)
			}
		}
	})

	t.Run("oversized_rejected", func(t *testing.T) {
		p := filepath.Join(dir, "big")
		if err := os.WriteFile(p, bytes.Repeat([]byte("a"), 32), 0o400); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
		if _, err := ReadCredential("big", 16); err == nil {
			t.Fatal("expected oversized credential to fail")
		}
	})

	t.Run("symlink_rejected", func(t *testing.T) {
		target := filepath.Join(dir, "real_secret")
		if err := os.WriteFile(target, []byte("secret"), 0o400); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(target, 0o600) })
		link := filepath.Join(dir, "sym_secret")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		if _, err := ReadCredential("sym_secret", 1024); err == nil {
			t.Fatal("expected symlink credential to be rejected")
		}
	})

	t.Run("unsafe_permissions_rejected", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix mode bits")
		}
		for _, tc := range []struct {
			name string
			mode os.FileMode
		}{
			{"world_readable", 0o644},
			{"world_writable", 0o666},
			{"group_writable", 0o660},
		} {
			p := filepath.Join(dir, tc.name)
			if err := os.WriteFile(p, []byte("secret"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, tc.mode); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadCredential(tc.name, 1024); err == nil {
				t.Errorf("ReadCredential(%q, mode=%#o) succeeded, want error", tc.name, tc.mode)
			}
		}
	})
}

func TestNotifyStatusUTF8(t *testing.T) {
	t.Parallel()
	cjk := strings.Repeat("中", 85)
	prefix := strings.Repeat("x", 253)
	for _, tc := range []struct{ name, in, want string }{
		{"ascii", strings.Repeat("a", 256), strings.Repeat("a", 256)},
		{"exact", cjk + "!", cjk + "!"},
		{"three_bytes", cjk + "中", cjk},
		{"four_bytes", prefix + "🌍", prefix},
		{"invalid", "a\xffb\x00c\nd", "a\uFFFDb c d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := formatNotifyReady(tc.in)
			if !utf8.ValidString(got) || got != "READY=1\nSTATUS="+tc.want {
				t.Fatalf("unexpected notification %q", got)
			}
		})
	}
}

func TestStartWatchdogLoopHealthGate(t *testing.T) {
	for _, interval := range []time.Duration{
		100 * time.Millisecond, 200 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond, time.Second, 30 * time.Second,
	} {
		t.Run(interval.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				step := interval / 2
				var sent atomic.Int32
				var healthy atomic.Bool
				healthy.Store(true)
				stop := startWatchdogLoop(t.Context(), interval, WatchdogOptions{Healthy: func(ctx context.Context) bool {
					deadline, ok := ctx.Deadline()
					if !ok || time.Until(deadline) != min(step/2, 5*time.Second) {
						t.Errorf("unexpected probe deadline %v", deadline)
					}
					return healthy.Load()
				}}, func() error {
					sent.Add(1)
					return nil
				})
				defer stop()
				synctest.Wait()
				advance := func(d time.Duration, want int32) {
					t.Helper()
					time.Sleep(d)
					synctest.Wait()
					if got := sent.Load(); got != want {
						t.Fatalf("sent %d heartbeats, want %d", got, want)
					}
				}
				advance(step-time.Nanosecond, 0)
				advance(time.Nanosecond, 1)
				advance(step, 2)
				healthy.Store(false)
				advance(2*step, 2)
				healthy.Store(true)
				advance(step, 3)
				stop()
				stop()
				advance(2*step, 3)
			})
		})
	}
}

func TestWatchdogExpiredProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		probed := false
		stop := startWatchdogLoop(t.Context(), 100*time.Millisecond, WatchdogOptions{Healthy: func(ctx context.Context) bool {
			<-ctx.Done()
			probed = true
			return true
		}}, func() error {
			t.Error("heartbeat after probe deadline")
			return nil
		})
		time.Sleep(80 * time.Millisecond)
		stop()
		if !probed {
			t.Fatal("probe did not run")
		}
	})
}

func TestWatchdogReportsSendFailureAndRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts int
		var reported []error
		stop := startWatchdogLoop(t.Context(), time.Second, WatchdogOptions{
			OnError: func(err error) { reported = append(reported, err) },
		}, func() error {
			attempts++
			if attempts == 1 {
				return context.DeadlineExceeded
			}
			return nil
		})
		time.Sleep(1100 * time.Millisecond)
		stop()
		if attempts != 2 || len(reported) != 1 || reported[0] != context.DeadlineExceeded {
			t.Fatalf("attempts=%d, errors=%v", attempts, reported)
		}
	})
}

func TestWatchdogStopWaitsForProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, exited := make(chan struct{}), make(chan struct{})
		stop := startWatchdogLoop(t.Context(), time.Second, WatchdogOptions{
			Healthy: func(ctx context.Context) bool {
				close(entered)
				<-ctx.Done()
				close(exited)
				return true
			},
		}, func() error { t.Error("heartbeat after stop"); return nil })
		<-entered
		stop()
		select {
		case <-exited:
		default:
			t.Fatal("stop returned before probe exit")
		}
	})
}
