package geo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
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
