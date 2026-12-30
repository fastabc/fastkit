//go:build linux

package daemon

import (
	"context"
	"os"
	"syscall"
	"time"
	"unsafe"
)

const clockMonotonic = 1 // CLOCK_MONOTONIC on Linux

func monotonicMicros() (uint64, error) {
	var ts syscall.Timespec
	_, _, errno := syscall.Syscall(syscall.SYS_CLOCK_GETTIME, uintptr(clockMonotonic), uintptr(unsafe.Pointer(&ts)), 0)
	if errno != 0 {
		return 0, errno
	}
	return uint64(ts.Sec)*1_000_000 + uint64(ts.Nsec)/1_000, nil
}

// NotifyRaw sends a raw sd_notify datagram to $NOTIFY_SOCKET.
// It returns (false, nil) when not running under systemd.
// When unsetEnv is true, NOTIFY_SOCKET is cleared so child processes do not inherit it.
func NotifyRaw(state string, unsetEnv bool) (bool, error) {
	socketPath := os.Getenv("NOTIFY_SOCKET")
	if socketPath == "" {
		return false, nil
	}
	if unsetEnv {
		_ = os.Unsetenv("NOTIFY_SOCKET")
	}
	if err := sendUnixgram(socketPath, state); err != nil {
		return false, err
	}
	return true, nil
}

// NotifyReady signals READY=1 with an optional human-readable STATUS string.
func NotifyReady(status string) (bool, error) {
	return NotifyRaw(formatNotifyReady(status), false)
}

// NotifyReloading emits RELOADING=1 with MONOTONIC_USEC for systemd Type=notify-reload.
func NotifyReloading(status string) (bool, error) {
	return notifyReloading(status, os.Getenv("NOTIFY_SOCKET"), monotonicMicros, sendUnixgram)
}

func notifyReloading(status, socket string, now func() (uint64, error), send func(string, string) error) (bool, error) {
	if socket == "" {
		return false, nil
	}
	usec, err := now()
	if err != nil {
		return false, err
	}
	if err := send(socket, formatNotifyReloading(usec, status)); err != nil {
		return false, err
	}
	return true, nil
}

// NotifyStopping signals STOPPING=1 with an optional STATUS string before draining.
func NotifyStopping(status string) (bool, error) {
	return NotifyRaw(formatNotifyStopping(status), false)
}

// NotifyStatus updates the service STATUS text displayed by systemctl status.
func NotifyStatus(status string) (bool, error) {
	return NotifyRaw(formatNotifyStatus(status), false)
}

// WatchdogTimeout returns the full timeout from WATCHDOG_USEC for this PID.
// Returns 0 when systemd watchdog is disabled for this process.
func WatchdogTimeout() time.Duration {
	return parseWatchdogTimeout(os.Getenv("WATCHDOG_USEC"), os.Getenv("WATCHDOG_PID"), os.Getpid())
}

// StartWatchdog snapshots the notification socket and watchdog timeout.
// It sends WATCHDOG=1 every half timeout while healthy. When disabled,
// the returned function is a no-op. Calling it repeatedly is safe. It
// cancels the current probe and waits for the loop and callbacks to exit.
func StartWatchdog(ctx context.Context, opts WatchdogOptions) func() {
	timeout, socket := WatchdogTimeout(), os.Getenv("NOTIFY_SOCKET")
	if timeout == 0 || socket == "" {
		return func() {}
	}
	return startWatchdogLoop(ctx, timeout, opts, func() error {
		return sendUnixgram(socket, "WATCHDOG=1")
	})
}
