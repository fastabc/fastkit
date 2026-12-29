package geo

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/gaissmai/bart"
)

type datReader struct {
	tables      map[string]*bart.Table[struct{}]
	country     *bart.Table[string]
	sortedCodes []string
}

func (d *datReader) matchCode(addr netip.Addr, upperCode string) bool {
	tbl := d.tables[upperCode]
	if tbl == nil {
		return false
	}
	_, ok := tbl.Lookup(addr)
	return ok
}

func (d *datReader) lookupCountry(addr netip.Addr) string {
	if d.country == nil {
		return ""
	}
	cc, ok := d.country.Lookup(addr)
	if !ok {
		return ""
	}
	return cc
}

func (d *datReader) prefixes(upperCode string) []netip.Prefix {
	tbl := d.tables[upperCode]
	if tbl == nil {
		return nil
	}
	out := make([]netip.Prefix, 0, tbl.Size())
	for pfx := range tbl.All() {
		out = append(out, pfx)
	}
	return out
}

func (d *datReader) codes() []string {
	return slices.Clone(d.sortedCodes)
}

func isISOCountryCode(upper string) bool {
	return len(upper) == 2 && upper[0] >= 'A' && upper[0] <= 'Z' && upper[1] >= 'A' && upper[1] <= 'Z'
}

// looksLikeGeoIPDat checks that head begins with a plausible protobuf GeoIPList
// field 1 (wire type 2) tag and bounded entry length.
func looksLikeGeoIPDat(head []byte) bool {
	if len(head) < 2 {
		return false
	}
	tag, n := binary.Uvarint(head)
	if n <= 0 || tag>>3 != 1 || tag&0x7 != wireBytes {
		return false
	}
	length, m := binary.Uvarint(head[n:])
	if m <= 0 || length == 0 || length > uint64(maxDatEntryBytes) {
		return false
	}
	return true
}

func validateGeoIPDatWire(data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("%w: empty payload", errDatCorrupt)
	}
	validEntries := 0
	for len(data) > 0 {
		fieldNum, wireType, n, err := consumeTag(data)
		if err != nil {
			return fmt.Errorf("%w: list tag: %v", errDatCorrupt, err)
		}
		data = data[n:]
		if fieldNum == 1 && wireType == wireBytes {
			entryBytes, m, err := consumeBytes(data)
			if err != nil {
				return fmt.Errorf("%w: entry bytes: %v", errDatCorrupt, err)
			}
			data = data[m:]
			code, err := validateGeoIPEntry(entryBytes)
			if err != nil {
				return err
			}
			if code != "" {
				validEntries++
			}
			continue
		}
		m, err := skipProtoBytes(data, wireType)
		if err != nil {
			return fmt.Errorf("%w: top-level field: %v", errDatCorrupt, err)
		}
		data = data[m:]
	}
	if validEntries == 0 {
		return fmt.Errorf("%w: no valid entries", errDatCorrupt)
	}
	return nil
}

func validateGeoIPEntry(b []byte) (string, error) {
	var code string
	for len(b) > 0 {
		fieldNum, wireType, n, err := consumeTag(b)
		if err != nil {
			return "", fmt.Errorf("%w: entry tag: %v", errDatCorrupt, err)
		}
		b = b[n:]
		switch {
		case fieldNum == 1 && wireType == wireBytes:
			raw, m, err := consumeBytes(b)
			if err != nil {
				return "", fmt.Errorf("%w: code bytes: %v", errDatCorrupt, err)
			}
			b = b[m:]
			code = strings.ToUpper(strings.TrimSpace(string(raw)))
		case fieldNum == 2 && wireType == wireBytes:
			raw, m, err := consumeBytes(b)
			if err != nil {
				return "", fmt.Errorf("%w: cidr bytes: %v", errDatCorrupt, err)
			}
			b = b[m:]
			if _, ok, err := parseDatCIDR(raw); err != nil {
				return "", err
			} else if !ok {
				return "", fmt.Errorf("%w: invalid cidr entry", errDatCorrupt)
			}
		default:
			m, err := skipProtoBytes(b, wireType)
			if err != nil {
				return "", fmt.Errorf("%w: entry field: %v", errDatCorrupt, err)
			}
			b = b[m:]
		}
	}
	return code, nil
}

func parseGeoIPDatBytes(data []byte, wanted map[string]struct{}) (*datReader, Metadata, error) {
	if len(data) == 0 {
		return nil, Metadata{}, fmt.Errorf("%w: empty payload", errDatCorrupt)
	}
	builder := newDatBuilder(len(wanted))
	totalEntries := 0
	for len(data) > 0 {
		fieldNum, wireType, n, err := consumeTag(data)
		if err != nil {
			return nil, Metadata{}, fmt.Errorf("%w: list tag: %v", errDatCorrupt, err)
		}
		data = data[n:]
		if fieldNum == 1 && wireType == wireBytes {
			entryBytes, m, err := consumeBytes(data)
			if err != nil {
				return nil, Metadata{}, fmt.Errorf("%w: entry bytes: %v", errDatCorrupt, err)
			}
			data = data[m:]
			if err := builder.parseEntry(entryBytes, wanted); err != nil {
				return nil, Metadata{}, err
			}
			totalEntries++
			continue
		}
		m, err := skipProtoBytes(data, wireType)
		if err != nil {
			return nil, Metadata{}, fmt.Errorf("%w: top-level field: %v", errDatCorrupt, err)
		}
		data = data[m:]
	}
	if totalEntries == 0 {
		return nil, Metadata{}, fmt.Errorf("%w: no entries found", errDatCorrupt)
	}
	return builder.build()
}

func openGeoIPDatFile(f *os.File, fileSize int64, wanted map[string]struct{}) (*datReader, Metadata, error) {
	builder := newDatBuilder(len(wanted))
	totalEntries, err := streamDatOpenFile(f, fileSize, wanted, func(_ string, entryBytes []byte) error {
		return builder.parseEntry(entryBytes, wanted)
	})
	if err != nil {
		return nil, Metadata{}, err
	}
	if totalEntries == 0 {
		return nil, Metadata{}, fmt.Errorf("%w: no entries found", errDatCorrupt)
	}
	return builder.build()
}

type datBuilder struct {
	tables  map[string]*bart.Table[struct{}]
	country *bart.Table[string]
}

func newDatBuilder(initCap int) *datBuilder {
	if initCap <= 0 {
		initCap = 16
	}
	return &datBuilder{
		tables:  make(map[string]*bart.Table[struct{}], initCap),
		country: new(bart.Table[string]),
	}
}

func (b *datBuilder) parseEntry(entry []byte, wanted map[string]struct{}) error {
	rawCode, found, err := findFirstField1Bytes(entry)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: entry missing country_code", errDatCorrupt)
	}
	code := strings.ToUpper(strings.TrimSpace(string(rawCode)))
	if code == "" {
		return fmt.Errorf("%w: empty country_code", errDatCorrupt)
	}
	if len(wanted) > 0 {
		if _, ok := wanted[code]; !ok {
			return nil
		}
	}

	tbl := b.tables[code]
	if tbl == nil {
		tbl = new(bart.Table[struct{}])
		b.tables[code] = tbl
	}
	storeCountry := isISOCountryCode(code)

	return dispatchGeoIPEntry(code, entry, func(_ string, pfx netip.Prefix) {
		tbl.Insert(pfx, struct{}{})
		if storeCountry {
			b.country.Insert(pfx, code)
		}
	})
}

func (b *datBuilder) build() (*datReader, Metadata, error) {
	codes := make([]string, 0, len(b.tables))
	for k := range b.tables {
		codes = append(codes, k)
	}
	slices.Sort(codes)
	meta := Metadata{
		Format:    FormatGeoIPDat,
		CodeCount: len(codes),
	}
	return &datReader{
		tables:      b.tables,
		country:     b.country,
		sortedCodes: codes,
	}, meta, nil
}
