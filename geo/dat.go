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
	onlyCountry string
	onlyTable   *bart.Table[struct{}]
	sortedCodes []string
}

func (d *datReader) tableFor(code string) *bart.Table[struct{}] {
	code = strings.TrimSpace(code)
	if len(code) <= 64 {
		// The folded key is only needed for this map lookup.
		var buf [64]byte
		for i := 0; i < len(code); i++ {
			c := code[i]
			if c >= 0x80 {
				return d.tables[strings.ToUpper(code)]
			}
			if c >= 'a' && c <= 'z' {
				c -= 'a' - 'A'
			}
			buf[i] = c
		}
		return d.tables[string(buf[:len(code)])]
	}
	return d.tables[strings.ToUpper(code)]
}

func (d *datReader) lookupCountry(addr netip.Addr) string {
	if d.country != nil {
		cc, _ := d.country.Lookup(addr)
		return cc
	}
	if d.onlyTable != nil && d.onlyTable.Contains(addr) {
		return d.onlyCountry
	}
	return ""
}

func (d *datReader) prefixes(code string) []netip.Prefix {
	tbl := d.tableFor(code)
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
// field 1 (wire type 2) tag and an entry that fits in the source. Only
// materialized groups need to fit the smaller per-group memory budget.
func looksLikeGeoIPDat(head []byte, size int64) bool {
	if len(head) < 2 {
		return false
	}
	tag, n := binary.Uvarint(head)
	if n <= 0 || tag>>3 != 1 || tag&0x7 != wireBytes {
		return false
	}
	length, m := binary.Uvarint(head[n:])
	headerBytes := int64(n + m)
	return m > 0 && length > 0 && headerBytes <= size && length <= uint64(size-headerBytes)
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

func validateGeoIPEntry(entry []byte) (string, error) {
	code, err := geoIPGroupCode(entry)
	if err != nil {
		return "", err
	}
	return code, dispatchGeoIPEntry(code, entry, nil)
}

func parseGeoIPDatBytes(data []byte, cfg openOptions) (*datReader, Metadata, error) {
	if len(data) == 0 {
		return nil, Metadata{}, fmt.Errorf("%w: empty payload", errDatCorrupt)
	}
	builder := newDatBuilder(cfg)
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
			if err := builder.parseEntry(entryBytes, cfg.wantedCodes); err != nil {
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

func openGeoIPDatFile(f *os.File, fileSize int64, cfg openOptions) (*datReader, Metadata, error) {
	builder := newDatBuilder(cfg)
	_, err := streamDatOpenFile(f, fileSize, cfg.wantedCodes, builder.addEntry)
	if err != nil {
		return nil, Metadata{}, err
	}
	return builder.build()
}

type datBuilder struct {
	datReader
	membershipOnly bool
}

func newDatBuilder(cfg openOptions) *datBuilder {
	initCap := len(cfg.wantedCodes)
	if initCap <= 0 {
		initCap = 16
	}
	return &datBuilder{
		datReader:      datReader{tables: make(map[string]*bart.Table[struct{}], initCap)},
		membershipOnly: cfg.membershipOnly,
	}
}

func geoIPGroupCode(entry []byte) (string, error) {
	rawCode, found, err := findFirstField1Bytes(entry)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("%w: entry missing country_code", errDatCorrupt)
	}
	code := strings.ToUpper(strings.TrimSpace(string(rawCode)))
	if code == "" {
		return "", fmt.Errorf("%w: empty country_code", errDatCorrupt)
	}
	return code, nil
}

func (b *datBuilder) parseEntry(entry []byte, wanted map[string]struct{}) error {
	code, err := geoIPGroupCode(entry)
	if err != nil {
		return err
	}
	if len(wanted) > 0 {
		if _, ok := wanted[code]; !ok {
			return nil
		}
	}

	if len(entry) > maxDatEntryBytes {
		return fmt.Errorf("%w: oversized entry (%d bytes)", errDatCorrupt, len(entry))
	}
	return b.addEntry(code, entry)
}

func (b *datBuilder) addEntry(code string, entry []byte) error {
	if code == "" {
		return fmt.Errorf("%w: empty country_code", errDatCorrupt)
	}
	tbl := b.tables[code]
	if tbl == nil {
		tbl = new(bart.Table[struct{}])
		b.tables[code] = tbl
	}
	var country *bart.Table[string]
	if !b.membershipOnly && isISOCountryCode(code) {
		// A single ISO code (even alongside named groups such as PRIVATE)
		// needs only its membership table. On the second ISO code, seed
		// the cross-country LPM index before inserting the new records so
		// equal-length ties still follow file order.
		if b.country == nil {
			if b.onlyTable == nil {
				b.onlyCountry, b.onlyTable = code, tbl
			} else if b.onlyCountry != code {
				b.country = new(bart.Table[string])
				for pfx := range b.onlyTable.All() {
					b.country.Insert(pfx, b.onlyCountry)
				}
				b.onlyCountry, b.onlyTable = "", nil
			}
		}
		country = b.country
	}

	return dispatchGeoIPEntry(code, entry, func(_ string, pfx netip.Prefix) {
		tbl.Insert(pfx, struct{}{})
		if country != nil {
			country.Insert(pfx, code)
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
	b.sortedCodes = codes
	return &b.datReader, meta, nil
}
