package httpx

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	date := now.Add(90 * time.Second)
	maxSeconds := int64(math.MaxInt64 / int64(time.Second))
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"0", 0},
		{"00012", 12 * time.Second},
		{" \t15\t ", 15 * time.Second},
		{strconv.FormatInt(maxSeconds, 10), time.Duration(maxSeconds) * time.Second},
		{date.Format(http.TimeFormat), 90 * time.Second},
		{date.In(time.FixedZone("GMT", 0)).Format(time.RFC850), 90 * time.Second},
		{date.Format(time.ANSIC), 90 * time.Second},
		{now.Format(http.TimeFormat), 0},
		{now.Add(-time.Second).Format(http.TimeFormat), 0},
	} {
		if got, err := ParseRetryAfter(tc.value, now); err != nil || got != tc.want {
			t.Errorf("ParseRetryAfter(%q) = (%v, %v), want %v", tc.value, got, err, tc.want)
		}
	}
	for _, value := range []string{
		"", " \t", "-1", "-0", "+1", "1.5", "1e3", "1, 2", "1 2", "１２", "1\r\n", "not-a-date",
		strconv.FormatInt(maxSeconds+1, 10), strings.Repeat("9", 200),
		"Thu, 24 Dec 9999 12:00:00 GMT", "Thursday, 24-Dec-26 12:01:30 PST",
		"Thursday, 24-Dec-26 12:01:30 XYZ", "Thu, 24 Dec 2026 12:01:30 GMT\r\n",
	} {
		if got, err := ParseRetryAfter(value, now); got != 0 || !errors.Is(err, ErrInvalidRetryAfter) {
			t.Errorf("bad value %q: got (%v, %v)", value, got, err)
		}
	}
}

func TestParseRetryAfterDateDurationBoundary(t *testing.T) {
	date := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	latest := date.Format(http.TimeFormat)
	// Test a non-integer-second clock, exactly the maximum representable
	// duration, and an overflow of one nanosecond (not just whole seconds).
	now := date.Add(-time.Duration(math.MaxInt64))
	if got, err := ParseRetryAfter(latest, now); err != nil || got != time.Duration(math.MaxInt64) {
		t.Fatalf("max delay = (%v, %v)", got, err)
	}
	if got, err := ParseRetryAfter(latest, now.Add(-time.Nanosecond)); got != 0 || !errors.Is(err, ErrInvalidRetryAfter) {
		t.Fatalf("overflow = (%v, %v)", got, err)
	}
	if got, err := ParseRetryAfter(latest, date.Add(-500*time.Millisecond)); err != nil || got != 500*time.Millisecond {
		t.Fatalf("subsecond delay = (%v, %v)", got, err)
	}
}
