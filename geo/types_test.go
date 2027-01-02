package geo

import (
	"bytes"
	"errors"
	"io"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

func TestReadMMDBSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		data      string
		size, max int64
		want      error
	}{
		{"exact limit", "abc", 3, 3, nil},
		{"max int64", "abc", 3, math.MaxInt64, nil},
		{"truncated", "ab", 3, 4, io.ErrUnexpectedEOF},
		{"extra at limit", "abcd", 3, 3, ErrSizeLimit},
		{"over limit", "abc", 3, 2, ErrSizeLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readMMDBSnapshot(bytes.NewBufferString(tc.data), tc.size, tc.max)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v; want %v", err, tc.want)
			}
			if tc.want == nil && string(got) != tc.data {
				t.Fatalf("got %q; want %q", got, tc.data)
			}
			if tc.want != nil && got != nil {
				t.Fatal("partial snapshot escaped")
			}
		})
	}
	if got, err := readMMDBSnapshot(bytes.NewBufferString("abcd"), 3, 4); err == nil || got != nil {
		t.Fatal("concurrently grown file accepted")
	}
}

func TestMMDBOpenFileLimitsAndOwnership(t *testing.T) {
	data, off, _, _, _, _ := buildCityData(t)
	raw := buildTestMMDB(t, 24, 4, []struct {
		prefix netip.Prefix
		offset int
	}{{netip.MustParsePrefix("203.0.113.0/24"), off}}, data, "GeoLite2-City")
	path := filepath.Join(t.TempDir(), "db.mmdb")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	db, err := OpenFile(path, WithMaxBytes(math.MaxInt64))
	if err != nil {
		t.Fatal(err)
	}
	if db.Metadata().ByteSize != len(raw) {
		t.Fatalf("metadata size=%d want=%d", db.Metadata().ByteSize, len(raw))
	}
	if _, err := OpenFile(path, WithMaxBytes(int64(len(raw))-1)); !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("limit error=%v", err)
	}
	if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := db.LookupCountry(netip.MustParseAddr("203.0.113.1")); got != "US" {
		t.Fatalf("snapshot changed: %q", got)
	}
	if _, err := OpenFile(t.TempDir()); err == nil {
		t.Fatal("directory accepted")
	}
}

func TestParseClientIPRejectsMalformed(t *testing.T) {
	for _, raw := range []string{"[8.8.8.8", "8.8.8.8]", "8.8.8.8%eth0", "8.8.8.8:garbage", "[2001:db8::1]:65536", "[[2001:db8::1]]"} {
		if addr, ok := ParseClientIP(raw); ok {
			t.Errorf("accepted malformed input %q: %v", raw, addr)
		}
	}
}

func TestParseClientIPAndNonPublic(t *testing.T) {
	for raw, want := range map[string]string{
		"203.0.113.10":            "203.0.113.10",
		"203.0.113.10:443":        "203.0.113.10",
		"203.0.113.10, 10.0.0.1":  "203.0.113.10",
		"198.51.100.0/24":         "198.51.100.0",
		"[2001:db8::1%eth0]:8443": "2001:db8::1",
		"::ffff:8.8.8.8":          "8.8.8.8",
	} {
		got, ok := ParseClientIP(raw)
		if !ok || got.String() != want {
			t.Fatalf("ParseClientIP(%q) = (%v, %v), want %s", raw, got, ok, want)
		}
	}
	if !IsNonPublicAddr(netip.MustParseAddr("10.0.0.1")) ||
		!IsNonPublicAddr(netip.MustParseAddr("100.64.0.1")) ||
		!IsNonPublicAddr(netip.MustParseAddr("203.0.113.1")) ||
		IsNonPublicAddr(netip.MustParseAddr("8.8.8.8")) {
		t.Fatal("IsNonPublicAddr classification mismatch")
	}
}
