package iox

import (
	"errors"
	"io"
	"math"
	"strings"
	"testing"
	"testing/iotest"
)

func TestReadAllMax(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		max  int64
		want error
	}{
		{"empty", "", 0, nil},
		{"zero with input", "a", 0, ErrLimitExceeded},
		{"below", "abc", 4, nil},
		{"exact", "abc", 3, nil},
		{"above", "abc", 2, ErrLimitExceeded},
		{"negative", "abc", -1, ErrInvalidLimit},
		{"largest limit", "abc", math.MaxInt64, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadAllMax(iotest.OneByteReader(strings.NewReader(tc.body)), tc.max)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err=%v want %v", err, tc.want)
			}
			if err != nil && got != nil {
				t.Fatal("partial read on error")
			}
			if err == nil && string(got) != tc.body {
				t.Fatalf("got %q", got)
			}
		})
	}
}

func TestReadAllMaxPropagatesReadError(t *testing.T) {
	boom := errors.New("broken input")
	for _, max := range []int64{1, 2} {
		_, err := ReadAllMax(io.MultiReader(strings.NewReader("x"), iotest.ErrReader(boom)), max)
		if !errors.Is(err, boom) {
			t.Fatalf("limit %d: got %v", max, err)
		}
	}
}
