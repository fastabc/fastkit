// Package systemd validates and renders Linux service units on any platform.
// The zero-value Manager installs, inspects and removes units with systemctl
// on Linux. Use the systemd/daemon subpackage inside a supervised process
// for notifications, watchdog heartbeats and credential paths.
package systemd
