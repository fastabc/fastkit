package geo

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

type datTransport map[string][]byte

func (r datTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, ok := r[req.URL.Path]
	if !ok {
		return nil, errors.New("unexpected test URL")
	}
	return &http.Response{
		StatusCode:    http.StatusOK,
		ContentLength: int64(len(body)),
		Body:          io.NopCloser(bytes.NewReader(body)),
		Header:        make(http.Header),
	}, nil
}

func TestDatUpdaterValidatesKindBeforeRename(t *testing.T) {
	ip := buildTestGeoIPDat(map[string][]netip.Prefix{"CN": {netip.MustParsePrefix("10.0.0.0/8")}})
	site := buildTestGeoSiteDat(map[string][]testSiteDomain{"CN": {{DomainTypeFull, "example.test"}}})
	const primary = "https://mirror.example/wrong"
	const backup = "https://mirror.example/valid"
	for _, tc := range []struct {
		name      string
		bad, good []byte
	}{
		{"geoip", site, ip},
		{"geosite", ip, site},
		{"malformed CIDR", groupRecord([]byte{10, 4, 1, 2, 3, 4, 16, 42}), ip},
		{"truncated nested record", groupRecord([]byte{10, 4, 1}), ip},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := NewUpdater(&http.Client{Transport: datTransport{"/wrong": tc.bad, "/valid": tc.good}})
			update := u.UpdateGeoIPFile
			if tc.name == "geosite" {
				update = u.UpdateGeoSiteFile
			}
			original := []byte("previous database")
			dest := writeDat(t, original)
			if _, err := update(context.Background(), dest, 0, []string{primary}, false); !errors.Is(err, errDatCorrupt) {
				t.Fatalf("validation: %v", err)
			}
			if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, original) {
				t.Fatalf("old database lost: %q, %v", got, err)
			}
			res, err := update(context.Background(), dest, 0, []string{primary, backup}, false)
			if err != nil || res.UsedURL != backup || res.SizeBytes != int64(len(tc.good)) {
				t.Fatalf("fallback: %+v, %v", res, err)
			}
			if got, err := os.ReadFile(dest); err != nil || !bytes.Equal(got, tc.good) {
				t.Fatalf("wrong replacement: %x, %v", got, err)
			}
			if entries, err := os.ReadDir(filepath.Dir(dest)); err != nil || len(entries) != 1 {
				t.Fatalf("temporary files left: %v, %v", entries, err)
			}
		})
	}
}

func TestDatValidatorWireBounds(t *testing.T) {
	ext := appendProtoBytes(nil, 7, make([]byte, 40<<10))
	cidr := appendProtoVarint(appendProtoBytes(nil, 1, []byte{192, 0, 2, 0}), 2, 24)
	valid := groupRecord(append(cidr, ext...))
	if err := validateProtoListFile(writeDat(t, valid), "geoip"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"no code", appendProtoBytes(nil, 1, appendProtoBytes(nil, 2, cidr))},
		{"truncated group", valid[:len(valid)-1]},
		{"truncated extension", groupRecord(append(cidr, ext[:len(ext)-1]...))},
		{"wrong wire type", appendProtoBytes(nil, 1, appendProtoVarint(appendProtoBytes(nil, 1, []byte("CN")), 2, 42))},
		{"crosses group boundary", append([]byte{10, 6, 10, 2, 'C', 'N', 18, 8}, valid...)},
		{"oversized field number", append(appendProtoVarint(nil, 1<<29, 1), valid...)},
		{"trailing invalid group", append(valid, 10, 2, 10, 0)},
		{"blank code", appendProtoBytes(nil, 1, appendProtoBytes(nil, 1, []byte(" \t")))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateProtoListFile(writeDat(t, tc.data), "geoip"); !errors.Is(err, errDatCorrupt) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func groupRecord(record []byte) []byte {
	entry := appendProtoBytes(nil, 1, []byte("TEST"))
	return appendProtoBytes(nil, 1, appendProtoBytes(entry, 2, record))
}

func checkedDatRecord(t *testing.T, raw []byte, kind string) (string, error) {
	t.Helper()
	path := writeDat(t, raw)
	return path, validateProtoListFile(path, kind)
}

func TestDatCIDRWireForms(t *testing.T) {
	ip := func(s string) []byte { return appendProtoBytes(nil, 1, netip.MustParseAddr(s).AsSlice()) }
	for _, tc := range []struct {
		name   string
		record []byte
		want   string
	}{
		{"default_v4", ip("0.0.0.0"), "0.0.0.0/0"},
		{"default_v6", ip("::"), "::/0"},
		{"reordered", append(appendProtoVarint(nil, 2, 24), ip("10.1.2.3")...), "10.1.2.0/24"},
		{"extended", appendProtoBytes(appendProtoVarint(ip("10.1.2.3"), 2, 24), 3, []byte("ext")), "10.1.2.0/24"},
		{"ipv6_128", appendProtoVarint(ip("2001:db8::1"), 2, 128), "2001:db8::1/128"},
		{"mapped", appendProtoVarint(ip("::ffff:192.0.2.3"), 2, 120), "192.0.2.0/24"},
		{"mapped_short", appendProtoVarint(ip("::ffff:192.0.2.3"), 2, 24), ""},
		{"missing_mask", ip("192.0.2.1"), ""},
		{"oversized_mask", appendProtoVarint(ip("192.0.2.1"), 2, 33), ""},
		{"truncated_mask", append(ip("192.0.2.1"), 0x10, 0x80), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := groupRecord(tc.record)
			_, wireErr := checkedDatRecord(t, raw, "geoip")
			db, err := ParseGeoIP(raw)
			if tc.want == "" {
				if err == nil || wireErr == nil || validateGeoIPDatWire(raw) == nil {
					t.Fatalf("accepted invalid CIDR, parse=%v validate=%v", err, wireErr)
				}
				return
			}
			if err != nil || wireErr != nil || validateGeoIPDatWire(raw) != nil || !slices.Equal(db.Prefixes("test"), []netip.Prefix{netip.MustParsePrefix(tc.want)}) {
				t.Fatalf("got %v, %v, %v", db.Prefixes("test"), err, wireErr)
			}
		})
	}
}

func TestDatSiteWireForms(t *testing.T) {
	value := appendProtoBytes(nil, 2, []byte("Example.org"))
	for _, tc := range []struct {
		name    string
		record  []byte
		want    uint8
		invalid bool
	}{
		{"plain_zero_omitted", value, DomainTypePlain, false},
		{"reordered", appendProtoVarint(slices.Clone(value), 1, uint64(DomainTypeFull)), DomainTypeFull, false},
		{"with_attributes", appendProtoBytes(append(appendProtoVarint(nil, 1, 2), value...), 3, make([]byte, 40<<10)), DomainTypeRootDomain, false},
		{"invalid_type", append(appendProtoVarint(nil, 1, 259), value...), 0, true},
		{"truncated_value", []byte{8, 3, 18, 12, 'a'}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := groupRecord(tc.record)
			path, validErr := checkedDatRecord(t, raw, "geosite")
			var n int
			err := StreamGeoSiteFile(path, nil, func(tag string, kind uint8, v []byte) {
				if kind != tc.want || tag != "TEST" || string(v) != "Example.org" {
					t.Fatalf("callback %q %d %q", tag, kind, v)
				}
				n++
			})
			db, parseErr := ParseSite(raw)
			if tc.invalid {
				if validErr == nil || err == nil || parseErr == nil || n != 0 {
					t.Fatalf("accepted invalid domain, validate=%v stream=%v parse=%v callbacks=%d", validErr, err, parseErr, n)
				}
			} else if validErr != nil || err != nil || parseErr != nil || n != 1 || !db.Match("example.org", "test") {
				t.Fatalf("validate=%v stream=%v parse=%v callbacks=%d", validErr, err, parseErr, n)
			}
		})
	}
}

func TestAutoFormatSkipsOversizedGeoIPGroup(t *testing.T) {
	groupLen := uint64(maxDatEntryBytes) + 1
	header := binary.AppendUvarint([]byte{0x0a}, groupLen)
	if DetectFormat(header) != "" {
		t.Fatal("a declared group outside the input is not a plausible DAT")
	}
	path := writeDat(t, nil)
	f, err := os.OpenFile(path, os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	code := appendProtoBytes(nil, 1, []byte("SKIP"))
	// A four-byte length and a one-byte tag precede the sparse extension.
	body := binary.AppendUvarint(append(code, 0x22), groupLen-uint64(len(code))-5)
	if _, err := f.Write(append(slices.Clone(header), body...)); err != nil {
		t.Fatal(err)
	}
	keep := buildTestGeoIPDat(map[string][]netip.Prefix{"JP": {netip.MustParsePrefix("192.0.2.0/24")}})
	if _, err := f.WriteAt(keep, int64(len(header))+int64(groupLen)); err != nil {
		t.Fatal(err)
	}
	db, err := OpenFile(path, WithWantedCodes("JP"))
	if err != nil || !db.MatchCode(netip.MustParseAddr("192.0.2.1"), "JP") {
		t.Fatalf("auto/selective open: %v", err)
	}
	if _, err := OpenFile(path, WithWantedCodes("SKIP")); !errors.Is(err, errDatCorrupt) {
		t.Fatalf("materialized group: %v", err)
	}
	if err := validateProtoListFile(path, "geoip"); !errors.Is(err, errDatCorrupt) {
		t.Fatalf("full file validation: %v", err)
	}
}
