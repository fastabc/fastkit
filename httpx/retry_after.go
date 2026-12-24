package httpx

import (
	"errors"
	"math"
	"net/http"
	"strings"
	"time"
)

// ErrInvalidRetryAfter identifies a missing, malformed, or unrepresentable
// Retry-After value. The untrusted header value is not included in the error.
var ErrInvalidRetryAfter = errors.New("httpx: invalid Retry-After")

// ParseRetryAfter parses a single HTTP Retry-After field value as nonnegative
// decimal seconds or an HTTP date (using http.ParseTime). now is the caller's
// clock reading, never an implicit time.Now. A date at or before now yields
// zero; an absent, invalid, negative, or overflowing value returns
// ErrInvalidRetryAfter. Callers decide whether a missing/invalid header falls
// back to a retry policy and whether multiple field values are acceptable.
func ParseRetryAfter(value string, now time.Time) (time.Duration, error) {
	value = strings.Trim(value, " \t")
	if value == "" {
		return 0, ErrInvalidRetryAfter
	}
	if value[0] >= '0' && value[0] <= '9' {
		const maxSeconds = uint64(math.MaxInt64 / int64(time.Second))
		var seconds uint64
		for i := 0; i < len(value); i++ {
			c := value[i]
			if c < '0' || c > '9' {
				return 0, ErrInvalidRetryAfter
			}
			digit := uint64(c - '0')
			if seconds > (maxSeconds-digit)/10 {
				return 0, ErrInvalidRetryAfter
			}
			seconds = seconds*10 + digit
		}
		return time.Duration(seconds) * time.Second, nil
	}
	// The comma forms (IMF-fixdate and RFC850-date) require GMT. The
	// standard parser would also accept arbitrary alphabetic RFC850 zones.
	if strings.Contains(value, ",") && !strings.HasSuffix(value, " GMT") {
		return 0, ErrInvalidRetryAfter
	}
	date, err := http.ParseTime(value)
	if err != nil {
		return 0, ErrInvalidRetryAfter
	}
	if !date.After(now) {
		return 0, nil
	}
	// Time.Sub saturates silently. Reject dates beyond a representable delay
	// instead of returning a misleading maximum-duration retry.
	if date.After(now.Add(time.Duration(math.MaxInt64))) {
		return 0, ErrInvalidRetryAfter
	}
	return date.Sub(now), nil
}
