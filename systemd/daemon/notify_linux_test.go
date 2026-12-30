//go:build linux

package daemon

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNotifyLinuxAbstractSocket(t *testing.T) {
	addr := &net.UnixAddr{Name: "@fastkit-notify-" + strconv.Itoa(os.Getpid()), Net: "unixgram"}
	conn, err := net.ListenUnixgram("unixgram", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	t.Setenv("NOTIFY_SOCKET", addr.Name)
	t.Setenv("WATCHDOG_PID", strconv.Itoa(os.Getpid()))
	t.Setenv("WATCHDOG_USEC", "100000")
	receive := func() string {
		t.Helper()
		if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 512)
		n, _, err := conn.ReadFromUnix(buf)
		if err != nil {
			t.Fatal(err)
		}
		return string(buf[:n])
	}
	if ok, err := NotifyReady(strings.Repeat("中", 86)); err != nil || !ok {
		t.Fatalf("ready = %t, %v", ok, err)
	}
	if got := receive(); got != "READY=1\nSTATUS="+strings.Repeat("中", 85) {
		t.Fatalf("ready datagram = %q", got)
	}
	if ok, err := NotifyReloading("reload"); !ok || err != nil {
		t.Fatal(err)
	}
	if got := receive(); !strings.HasPrefix(got, "RELOADING=1\nMONOTONIC_USEC=") || !strings.HasSuffix(got, "\nSTATUS=reload") || strings.Contains(got, "USEC=0\n") {
		t.Fatalf("reloading = %q", got)
	}
	if ok, err := NotifyStatus("working"); !ok || err != nil {
		t.Fatal(err)
	}
	if got := receive(); got != "STATUS=working" {
		t.Fatalf("status = %q", got)
	}
	if timeout := WatchdogTimeout(); timeout != 100*time.Millisecond {
		t.Fatalf("watchdog timeout = %v", timeout)
	}
	if ok, err := NotifyStopping("draining"); !ok || err != nil {
		t.Fatal(err)
	}
	if got := receive(); got != "STOPPING=1\nSTATUS=draining" {
		t.Fatalf("stopping = %q", got)
	}
	if ok, err := NotifyRaw("CUSTOM=value", true); !ok || err != nil || os.Getenv("NOTIFY_SOCKET") != "" {
		t.Fatalf("raw = %v %v", ok, err)
	}
	if got := receive(); got != "CUSTOM=value" {
		t.Fatalf("raw = %q", got)
	}
	t.Setenv("NOTIFY_SOCKET", addr.Name)
	stop := StartWatchdog(t.Context(), WatchdogOptions{Healthy: func(context.Context) bool { return true }})
	defer stop()
	t.Setenv("NOTIFY_SOCKET", "")
	if got := receive(); got != "WATCHDOG=1" {
		t.Errorf("watchdog datagram = %q", got)
	}
}

func TestNotifyRawAndWatchdogErrors(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "invalid")
	t.Setenv("WATCHDOG_PID", "")
	t.Setenv("WATCHDOG_USEC", "20000")
	errors := make(chan error, 1)
	stop := StartWatchdog(t.Context(), WatchdogOptions{OnError: func(err error) {
		select {
		case errors <- err:
		default:
		}
	}})
	defer stop()
	select {
	case err := <-errors:
		if err == nil || !strings.Contains(err.Error(), "NOTIFY_SOCKET") {
			t.Fatalf("unexpected failure %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no send failure reported")
	}
	stop()
	if ok, err := NotifyRaw("READY=1", true); ok || err == nil || os.Getenv("NOTIFY_SOCKET") != "" {
		t.Fatalf("invalid socket: %t %v", ok, err)
	}
	if ok, err := NotifyRaw("READY=1", false); ok || err != nil {
		t.Fatalf("absent socket: %t %v", ok, err)
	}
}

func TestReloadingClockErrorDoesNotSend(t *testing.T) {
	called := false
	send := func(string, string) error { called = true; return nil }
	now := func() (uint64, error) { return 0, os.ErrInvalid }
	if ok, err := notifyReloading("restart", "@fixture", now, send); ok || err != os.ErrInvalid || called {
		t.Fatalf("sent=%v %v called=%v", ok, err, called)
	}
	if ok, err := notifyReloading("restart", "", now, send); ok || err != nil || called {
		t.Fatalf("absent socket=%v %v", ok, err)
	}
}
