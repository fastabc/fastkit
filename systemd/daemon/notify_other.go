//go:build !linux

package daemon

import (
	"context"
	"time"
)

// NotifyRaw is a no-op outside Linux.
func NotifyRaw(_ string, _ bool) (bool, error) { return false, nil }

// NotifyReady is a no-op outside Linux.
func NotifyReady(_ string) (bool, error) { return false, nil }

// NotifyReloading is a no-op outside Linux.
func NotifyReloading(_ string) (bool, error) { return false, nil }

// NotifyStopping is a no-op outside Linux.
func NotifyStopping(_ string) (bool, error) { return false, nil }

// NotifyStatus is a no-op outside Linux.
func NotifyStatus(_ string) (bool, error) { return false, nil }

// WatchdogTimeout returns 0 outside Linux.
func WatchdogTimeout() time.Duration { return 0 }

// StartWatchdog returns a no-op stop func outside Linux.
func StartWatchdog(_ context.Context, _ WatchdogOptions) func() {
	return func() {}
}
