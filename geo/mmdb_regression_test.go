package geo

import (
	"bytes"
	"errors"
	"math"
	"net/netip"
	"slices"
	"testing"
)

func TestMMDBMetadataRejectsNumericOverflow(t *testing.T) {
	for _, tc := range []struct {
		field   string
		kind    int
		encoded []byte
	}{
		{"ip_version", mmdbTypeUint32, []byte{1, 0, 4}},
		{"record_size", mmdbTypeUint32, []byte{1, 0, 24}},
		{"node_count", mmdbTypeUint64, []byte{1, 0, 0, 0, 1}},
		{"ip_version", mmdbTypeUint16, []byte{0, 0, 4}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			raw := buildTestMMDB(t, 24, 4, nil, nil, "Country")
			keyEnd := bytes.Index(raw, []byte(tc.field)) + len(tc.field)
			if keyEnd < len(tc.field) {
				t.Fatalf("no %s metadata", tc.field)
			}
			var replacement mmdbBuilder
			replacement.writeCtrl(tc.kind, len(tc.encoded))
			replacement.data.Write(tc.encoded)
			// These valid metadata fields occupy one control and one payload byte in the fixture.
			raw = slices.Replace(raw, keyEnd, keyEnd+2, replacement.data.Bytes()...)
			if _, err := OpenBytes(raw); !errors.Is(err, errMMDBCorrupt) {
				t.Fatalf("OpenBytes: %v, want corrupt MMDB", err)
			}
		})
	}
}

func TestMMDBASNumberRange(t *testing.T) {
	for _, tc := range []struct {
		name    string
		encoded []byte
		want    ASN
	}{
		{"max_uint32", []byte{0xff, 0xff, 0xff, 0xff}, ASN{Number: math.MaxUint32, Org: "Example"}},
		{"overflow", []byte{1, 0, 0, 0, 1}, ASN{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b mmdbBuilder
			b.writeMapHeader(2)
			b.writeString("autonomous_system_number")
			b.writeCtrl(mmdbTypeUint64, len(tc.encoded))
			b.data.Write(tc.encoded)
			b.writeString("autonomous_system_organization")
			b.writeString("Example")
			raw := buildTestMMDB(t, 24, 4, []struct {
				prefix netip.Prefix
				offset int
			}{{netip.MustParsePrefix("192.0.2.0/24"), 0}}, b.data.Bytes(), "ASN")
			db, err := OpenBytes(raw)
			if err != nil {
				t.Fatal(err)
			}
			if got := db.LookupASN(netip.MustParseAddr("192.0.2.1")); got != tc.want {
				t.Fatalf("LookupASN = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestMMDBNestedPointersResumeAtNextSibling(t *testing.T) {
	var b mmdbBuilder
	// Both maps are shared, out-of-line values. Their pointer continuations
	// must not depend on their position relative to the referring record.
	names := b.writeMapHeader(2)
	b.writeString("zh")
	b.writeString("日本")
	b.writeString("en")
	b.writeString("Japan")
	entity := b.writeMapHeader(2)
	b.writeString("names")
	b.writePointer(uint32(names))
	b.writeString("iso_code")
	b.writeString(" jp ")
	record := b.writeMapHeader(4)
	b.writeString("country_code")
	b.writeString("SG")
	b.writeString("registered_country")
	b.writeMapHeader(1)
	b.writeString("iso_code")
	b.writeString("US")
	b.writeString("country")
	b.writePointer(uint32(entity))
	b.writeString("city")
	b.writeString("Tokyo")

	raw := buildTestMMDB(t, 28, 4, []struct {
		prefix netip.Prefix
		offset int
	}{{netip.MustParsePrefix("192.0.2.0/24"), record}}, b.data.Bytes(), "City")
	db, err := OpenBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	addr := netip.MustParseAddr("192.0.2.42")
	if got := db.LookupCountry(addr); got != "JP" {
		t.Fatalf("LookupCountry = %q", got)
	}
	if got := db.LookupLocation(addr); got != (Location{Country: "Japan", CountryCode: "JP", City: "Tokyo"}) {
		t.Fatalf("LookupLocation = %+v", got)
	}
}

func TestMMDBIncompleteEntityDoesNotLeakPartialCountry(t *testing.T) {
	var b mmdbBuilder
	// Wrong type for the second map key: the first field is not a usable entity.
	b.writeMapHeader(2)
	b.writeString("iso_code")
	b.writeString("US")
	b.writeUint16(1)
	b.writeString("unused")
	record := b.writeMapHeader(1)
	b.writeString("country")
	b.writePointer(0)
	raw := buildTestMMDB(t, 24, 4, []struct {
		prefix netip.Prefix
		offset int
	}{{netip.MustParsePrefix("192.0.2.0/24"), record}}, b.data.Bytes(), "Country")
	db, err := OpenBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	addr := netip.MustParseAddr("192.0.2.1")
	if db.LookupCountry(addr) != "" || !db.LookupLocation(addr).IsZero() {
		t.Fatal("invalid country entity escaped as a partial result")
	}
}
