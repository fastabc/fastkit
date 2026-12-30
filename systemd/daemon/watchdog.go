package daemon

import (
	"context"
	"math"
	"strconv"
	"strings"
	"time"
)

const maxWatchdogProbe = 5 * time.Second

// WatchdogOptions configures one watchdog loop. Callbacks run serially
// on the loop goroutine. They must return promptly and must not call stop.
type WatchdogOptions struct {
	// Healthy gates each heartbeat. A nil probe is always healthy.
	// Return before the context expires (a quarter timeout, capped at 5s).
	// A false or late result suppresses that heartbeat.
	Healthy func(context.Context) bool
	// OnError reports a failed send. The next tick will try again.
	// If nil, send errors are ignored.
	OnError func(error)
}

func parseWatchdogTimeout(rawUsec, rawPID string, selfPID int) time.Duration {
	if trimmedPID := strings.TrimSpace(rawPID); trimmedPID != "" {
		pid, err := strconv.Atoi(trimmedPID)
		if err != nil || pid != selfPID {
			return 0
		}
	}
	raw := strings.TrimSpace(rawUsec)
	if raw == "" {
		return 0
	}
	usec, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || usec <= 0 || usec > math.MaxInt64/int64(time.Microsecond) {
		return 0
	}
	return time.Duration(usec) * time.Microsecond
}

func startWatchdogLoop(
	ctx context.Context,
	timeout time.Duration,
	opts WatchdogOptions,
	send func() error,
) func() {
	step := timeout / 2
	if step <= 0 || send == nil || ctx.Err() != nil {
		return func() {}
	}
	probeTimeout := min(maxWatchdogProbe, max(time.Nanosecond, step/2))
	wctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(step)
		defer t.Stop()
		for {
			select {
			case <-wctx.Done():
				return
			case <-t.C:
				if wctx.Err() != nil {
					return
				}
				if opts.Healthy != nil {
					deadline := time.Now().Add(probeTimeout)
					pctx, pcancel := context.WithDeadline(wctx, deadline)
					ok := opts.Healthy(pctx) && pctx.Err() == nil && time.Now().Before(deadline)
					pcancel()
					if !ok {
						continue
					}
				}
				if wctx.Err() != nil {
					return
				}
				if err := send(); err != nil && opts.OnError != nil {
					opts.OnError(err)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
