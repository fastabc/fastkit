//go:build !linux

package daemon

import (
	"context"
	"os"
	"testing"
)

func TestNotifyUnsupportedPlatform(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "unused")
	t.Setenv("WATCHDOG_USEC", "100000")
	for _, notify := range []func(string) (bool, error){NotifyReady, NotifyReloading, NotifyStopping, NotifyStatus} {
		if sent, err := notify("test"); sent || err != nil {
			t.Fatalf("notification result = (%v, %v)", sent, err)
		}
	}
	if sent, err := NotifyRaw("READY=1", true); sent || err != nil || os.Getenv("NOTIFY_SOCKET") != "unused" {
		t.Fatalf("NotifyRaw result = (%v, %v), socket = %q", sent, err, os.Getenv("NOTIFY_SOCKET"))
	}
	if WatchdogTimeout() != 0 {
		t.Fatal("watchdog enabled outside Linux")
	}
	stop := StartWatchdog(t.Context(), WatchdogOptions{Healthy: func(context.Context) bool { t.Error("unexpected probe"); return true }})
	stop()
	stop()
}
