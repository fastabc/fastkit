// Package daemon implements service-side systemd notifications, watchdog
// heartbeats and credential path resolution without invoking systemctl.
// Notifications and watchdogs are no-ops outside Linux. Use NotifyRaw
// only for trusted protocol fields. The typed helpers sanitize status text.
package daemon

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxNotifyStatusLen = 256

func sanitizeNotifyStatus(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.ReplaceAll(s, "\x00", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	if len(s) > maxNotifyStatusLen {
		end := maxNotifyStatusLen
		for !utf8.RuneStart(s[end]) {
			end--
		}
		return s[:end]
	}
	return s
}

func formatNotifyReady(status string) string {
	msg := "READY=1"
	if s := sanitizeNotifyStatus(status); s != "" {
		msg += "\nSTATUS=" + s
	}
	return msg
}

func formatNotifyReloading(monotonicUsec uint64, status string) string {
	msg := "RELOADING=1\nMONOTONIC_USEC=" + strconv.FormatUint(monotonicUsec, 10)
	if s := sanitizeNotifyStatus(status); s != "" {
		msg += "\nSTATUS=" + s
	}
	return msg
}

func formatNotifyStopping(status string) string {
	msg := "STOPPING=1"
	if s := sanitizeNotifyStatus(status); s != "" {
		msg += "\nSTATUS=" + s
	}
	return msg
}

func formatNotifyStatus(status string) string {
	return "STATUS=" + sanitizeNotifyStatus(status)
}
