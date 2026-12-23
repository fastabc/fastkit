package errx

import (
	"fmt"
	"runtime"
	"strings"
)

type safeError struct {
	message string
	cause   error
}

// SafeError returns an error whose Error() string exposes only message while
// keeping cause reachable via errors.Is and errors.As. Use it at boundaries
// where underlying SDK or I/O errors may embed credentials or payloads.
func SafeError(message string, cause error) error {
	if cause == nil {
		return &safeError{message: message}
	}
	return &safeError{message: message, cause: cause}
}

func (e *safeError) Error() string { return e.message }
func (e *safeError) Unwrap() error { return e.cause }

// PanicError captures the top non-runtime caller frame of a recovered panic
// without exposing the potentially sensitive panic value in Error().
type PanicError struct {
	frame string
}

// RecoverPanic converts a non-nil recovered panic value into a *PanicError
// recording only the source location (function/file:line). Returns nil if r is nil.
func RecoverPanic(r any) error {
	if r == nil {
		return nil
	}
	return &PanicError{frame: topCallerFrame()}
}

func (e *PanicError) Error() string {
	if e == nil || e.frame == "" {
		return "errx: panic recovered"
	}
	return fmt.Sprintf("errx: panic recovered at %s", e.frame)
}

// Frame returns the captured caller frame string.
func (e *PanicError) Frame() string {
	if e == nil {
		return ""
	}
	return e.frame
}

func topCallerFrame() string {
	var pcs [16]uintptr
	n := runtime.Callers(3, pcs[:])
	if n == 0 {
		return ""
	}
	frames := runtime.CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
		if !strings.HasPrefix(fr.Function, "runtime.") && !strings.Contains(fr.Function, "/errx.RecoverPanic") {
			if fr.File != "" {
				return fmt.Sprintf("%s:%d", fr.File, fr.Line)
			}
			return fr.Function
		}
		if !more {
			return ""
		}
	}
}
