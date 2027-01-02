package geo

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net/netip"
	"slices"
	"testing"
)

type mmdbBuilder struct {
	data bytes.Buffer
}

func (b *mmdbBuilder) writeCtrl(typ, size int) {
	var szBits byte
	var extra []byte
	switch {
	case size < 29:
		szBits = byte(size)
	case size < 285:
		szBits = 29
		extra = []byte{byte(size - 29)}
	default:
		szBits = 30
		var buf [2]byte
		binary.BigEndian.PutUint16(buf[:], uint16(size-285))
		extra = buf[:]
	}
	if typ >= 7 {
		b.data.WriteByte(szBits)
		b.data.WriteByte(byte(typ - 7))
	} else {
		b.data.WriteByte(byte(typ<<5) | szBits)
	}
	if len(extra) > 0 {
		b.data.Write(extra)
	}
}

func (b *mmdbBuilder) writeString(s string) int {
	off := b.data.Len()
	b.writeCtrl(mmdbTypeString, len(s))
	b.data.WriteString(s)
	return off
}

func (b *mmdbBuilder) writeUint32(v uint32) int {
	off := b.data.Len()
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], v)
	i := 0
	for i < 3 && buf[i] == 0 {
		i++
	}
	payload := buf[i:]
	if v == 0 {
		payload = nil
	}
	b.writeCtrl(mmdbTypeUint32, len(payload))
	b.data.Write(payload)
	return off
}

func (b *mmdbBuilder) writeUint16(v uint16) int {
	off := b.data.Len()
	var buf [2]byte
	binary.BigEndian.PutUint16(buf[:], v)
	payload := buf[:]
	if v == 0 {
		payload = nil
	} else if buf[0] == 0 {
		payload = buf[1:]
	}
	b.writeCtrl(mmdbTypeUint16, len(payload))
	b.data.Write(payload)
	return off
}

func (b *mmdbBuilder) writeBool(v bool) int {
	off := b.data.Len()
	sz := byte(0)
	if v {
		sz = 1
	}
	b.data.WriteByte(sz)
	b.data.WriteByte(byte(mmdbTypeBool - 7))
	return off
}

func (b *mmdbBuilder) writePointer(target uint32) {
	switch {
	case target < 2048:
		b.data.WriteByte(byte(mmdbTypePointer<<5) | byte((target>>8)&0x07))
		b.data.WriteByte(byte(target))
	case target < 526336:
		adj := target - 2048
		b.data.WriteByte(byte(mmdbTypePointer<<5) | (1 << 3) | byte((adj>>16)&0x07))
		b.data.WriteByte(byte(adj >> 8))
		b.data.WriteByte(byte(adj))
	default:
		adj := target - 526336
		b.data.WriteByte(byte(mmdbTypePointer<<5) | (2 << 3) | byte((adj>>24)&0x07))
		b.data.WriteByte(byte(adj >> 16))
		b.data.WriteByte(byte(adj >> 8))
		b.data.WriteByte(byte(adj))
	}
}

func (b *mmdbBuilder) writeMapHeader(n int) int {
	off := b.data.Len()
	b.writeCtrl(mmdbTypeMap, n)
	return off
}

func (b *mmdbBuilder) writeArrayHeader(n int) int {
	off := b.data.Len()
	b.writeCtrl(mmdbTypeArray, n)
	return off
}

func buildTestMMDB(t *testing.T, recordSize uint16, ipVersion uint16, entries []struct {
	prefix netip.Prefix
	offset int
}, dataSection []byte, dbType string) []byte {
	t.Helper()
	type node struct{ left, right uint32 }
	nodes := []node{{0, 0}}

	// Build a minimal trie. For ipVersion==6, IPv4 prefixes are inserted under ::/96.
	const sentinel = ^uint32(0)
	for i := range nodes {
		nodes[i] = node{sentinel, sentinel}
	}

	insert := func(bits []int, dataOff int) {
		cur := uint32(0)
		for i, bit := range bits {
			isLast := i == len(bits)-1
			val := nodes[cur].left
			if bit == 1 {
				val = nodes[cur].right
			}
			if isLast {
				leaf := uint32(0x40000000) | uint32(dataOff)
				if bit == 1 {
					nodes[cur].right = leaf
				} else {
					nodes[cur].left = leaf
				}
				return
			}
			if val == sentinel || (val&0x40000000) != 0 {
				nodes = append(nodes, node{sentinel, sentinel})
				val = uint32(len(nodes) - 1)
				if bit == 1 {
					nodes[cur].right = val
				} else {
					nodes[cur].left = val
				}
			}
			cur = val
		}
	}

	for _, e := range entries {
		pfx := e.prefix.Masked()
		addr := pfx.Addr()
		var raw []byte
		var bitCount int
		if ipVersion == 6 {
			a16 := addr.As16()
			if addr.Is4() {
				a16 = netip.AddrFrom16([16]byte{12: addr.As4()[0], 13: addr.As4()[1], 14: addr.As4()[2], 15: addr.As4()[3]}).As16()
				bitCount = 96 + pfx.Bits()
			} else {
				bitCount = pfx.Bits()
			}
			raw = a16[:]
		} else {
			a4 := addr.As4()
			raw = a4[:]
			bitCount = pfx.Bits()
		}
		bits := make([]int, bitCount)
		for i := range bitCount {
			bits[i] = int((raw[i>>3] >> uint(7-(i&7))) & 1)
		}
		insert(bits, e.offset)
	}

	nodeCount := uint32(len(nodes))
	resolve := func(v uint32) uint32 {
		if v == sentinel {
			return nodeCount
		}
		if (v & 0x40000000) != 0 {
			return nodeCount + mmdbDataSepSize + (v &^ 0x40000000)
		}
		return v
	}

	var out bytes.Buffer
	for _, n := range nodes {
		l, r := resolve(n.left), resolve(n.right)
		switch recordSize {
		case 24:
			out.Write([]byte{byte(l >> 16), byte(l >> 8), byte(l), byte(r >> 16), byte(r >> 8), byte(r)})
		case 28:
			mid := byte(((l>>24)&0x0f)<<4 | ((r >> 24) & 0x0f))
			out.Write([]byte{byte(l >> 16), byte(l >> 8), byte(l), mid, byte(r >> 16), byte(r >> 8), byte(r)})
		case 32:
			var buf [8]byte
			binary.BigEndian.PutUint32(buf[:4], l)
			binary.BigEndian.PutUint32(buf[4:], r)
			out.Write(buf[:])
		default:
			t.Fatalf("unsupported recordSize %d", recordSize)
		}
	}
	out.Write(make([]byte, mmdbDataSepSize))
	out.Write(dataSection)
	out.Write(mmdbMetadataMarker)

	var meta mmdbBuilder
	meta.writeMapHeader(7)
	meta.writeString("binary_format_major_version")
	meta.writeUint16(2)
	meta.writeString("binary_format_minor_version")
	meta.writeUint16(0)
	meta.writeString("database_type")
	meta.writeString(dbType)
	meta.writeString("build_epoch")
	meta.writeUint32(1700000000)
	meta.writeString("ip_version")
	meta.writeUint16(ipVersion)
	meta.writeString("node_count")
	meta.writeUint32(nodeCount)
	meta.writeString("record_size")
	meta.writeUint16(recordSize)
	out.Write(meta.data.Bytes())
	return out.Bytes()
}

func buildCityData(t *testing.T) (data []byte, usOff, jpOff, regOnlyOff, flatOff, asnOff int) {
	t.Helper()
	var b mmdbBuilder
	enKey := b.writeString("en")
	usISO := b.writeString("US")
	usName := b.writeString("United States")

	usOff = b.writeMapHeader(3)
	b.writeString("country")
	b.writeMapHeader(2)
	b.writeString("iso_code")
	b.writePointer(uint32(usISO))
	b.writeString("names")
	b.writeMapHeader(1)
	b.writePointer(uint32(enKey))
	b.writePointer(uint32(usName))
	b.writeString("subdivisions")
	b.writeArrayHeader(1)
	b.writeMapHeader(2)
	b.writeString("iso_code")
	b.writeString("CA")
	b.writeString("names")
	b.writeMapHeader(1)
	b.writePointer(uint32(enKey))
	b.writeString("California")
	b.writeString("city")
	b.writeMapHeader(1)
	b.writeString("names")
	b.writeMapHeader(2)
	b.writeString("zh-CN")
	b.writeString("圣何塞")
	b.writePointer(uint32(enKey))
	b.writeString("San Jose")

	jpOff = b.writeMapHeader(3)
	b.writeString("country")
	b.writeMapHeader(2)
	b.writeString("iso_code")
	b.writeString("JP")
	b.writeString("names")
	b.writeMapHeader(1)
	b.writeString("zh-CN")
	b.writeString("日本")
	b.writeString("subdivisions")
	b.writeArrayHeader(1)
	b.writeMapHeader(1)
	b.writeString("iso_code")
	b.writeString("13")
	b.writeString("city")
	b.writeMapHeader(1)
	b.writeString("names")
	b.writeMapHeader(1)
	b.writePointer(uint32(enKey))
	b.writeString("Tokyo")

	regOnlyOff = b.writeMapHeader(2)
	b.writeString("registered_country")
	b.writeMapHeader(2)
	b.writeString("iso_code")
	b.writeString("DE")
	b.writeString("names")
	b.writeMapHeader(1)
	b.writePointer(uint32(enKey))
	b.writeString("Germany")
	b.writeString("is_anonymous")
	b.writeBool(true)

	flatOff = b.writeMapHeader(4)
	b.writeString("country_code")
	b.writeString("SG")
	b.writeString("country_name")
	b.writeString("Singapore")
	b.writeString("state1")
	b.writeString("Central")
	b.writeString("city")
	b.writeString("Singapore")

	asnOff = b.writeMapHeader(2)
	b.writeString("autonomous_system_number")
	b.writeUint32(13335)
	b.writeString("autonomous_system_organization")
	b.writeString("Cloudflare, Inc.")

	return b.data.Bytes(), usOff, jpOff, regOnlyOff, flatOff, asnOff
}

func TestMMDBRecordSizesAndSchemas(t *testing.T) {
	data, usOff, jpOff, regOnlyOff, flatOff, asnOff := buildCityData(t)
	entries := []struct {
		prefix netip.Prefix
		offset int
	}{
		{netip.MustParsePrefix("203.0.113.0/24"), usOff},
		{netip.MustParsePrefix("198.51.100.0/24"), jpOff},
		{netip.MustParsePrefix("192.0.2.0/24"), regOnlyOff},
		{netip.MustParsePrefix("1.1.1.0/24"), flatOff},
		{netip.MustParsePrefix("2001:db8::/32"), usOff},
	}

	for _, recSize := range []uint16{24, 28, 32} {
		raw := buildTestMMDB(t, recSize, 6, entries, data, "GeoLite2-City")
		if got := DetectFormat(raw); got != FormatMMDB {
			t.Fatalf("recSize=%d DetectFormat = %q, want mmdb", recSize, got)
		}
		db, err := OpenBytes(raw)
		if err != nil {
			t.Fatalf("recSize=%d OpenBytes: %v", recSize, err)
		}
		if db.Metadata().RecordSize != recSize || db.Metadata().DatabaseType != "GeoLite2-City" {
			t.Fatalf("unexpected metadata: %+v", db.Metadata())
		}
		if got := db.LookupLocation(netip.MustParseAddr("203.0.113.10")); got != (Location{
			Country: "United States", CountryCode: "US", Region: "California", City: "San Jose",
		}) {
			t.Fatalf("recSize=%d US loc = %+v", recSize, got)
		}
		if got := db.LookupLocation(netip.MustParseAddr("2001:db8::1")); got.CountryCode != "US" || got.City != "San Jose" {
			t.Fatalf("recSize=%d IPv6 loc = %+v", recSize, got)
		}
		if got := db.LookupLocation(netip.MustParseAddr("198.51.100.7")); got != (Location{
			Country: "日本", CountryCode: "JP", Region: "13", City: "Tokyo",
		}) {
			t.Fatalf("recSize=%d JP loc = %+v", recSize, got)
		}
		if got := db.LookupLocation(netip.MustParseAddr("192.0.2.5")); got.CountryCode != "DE" || got.Country != "Germany" {
			t.Fatalf("recSize=%d registered_country fallback = %+v", recSize, got)
		}
		if got := db.LookupLocation(netip.MustParseAddr("1.1.1.1")); got != (Location{
			Country: "Singapore", CountryCode: "SG", Region: "Central", City: "Singapore",
		}) {
			t.Fatalf("recSize=%d flat loc = %+v", recSize, got)
		}
		if !db.MatchCode(netip.MustParseAddr("203.0.113.10"), "us") || db.MatchCode(netip.MustParseAddr("203.0.113.10"), "jp") {
			t.Fatalf("recSize=%d MatchCode failed", recSize)
		}
		if got := db.LookupCountry(netip.MustParseAddr("8.8.8.8")); got != "" {
			t.Fatalf("recSize=%d unmapped IP = %q, want empty", recSize, got)
		}
	}

	asnRaw := buildTestMMDB(t, 24, 6, []struct {
		prefix netip.Prefix
		offset int
	}{{netip.MustParsePrefix("1.1.1.0/24"), asnOff}}, data, "GeoLite2-ASN")
	asnDB, err := OpenBytes(asnRaw)
	if err != nil {
		t.Fatalf("OpenBytes ASN: %v", err)
	}
	if got := asnDB.LookupASN(netip.MustParseAddr("1.1.1.1")); got != (ASN{Number: 13335, Org: "Cloudflare, Inc."}) {
		t.Fatalf("LookupASN = %+v", got)
	}
}

func TestMMDBRejectsCorruptAndCyclicPointers(t *testing.T) {
	if _, err := OpenBytes([]byte("not an mmdb"), WithFormat(FormatMMDB)); err == nil {
		t.Fatal("expected error for missing marker")
	}
	var b mmdbBuilder
	// Self-referential pointer at offset 0.
	b.writePointer(0)
	raw := buildTestMMDB(t, 24, 6, []struct {
		prefix netip.Prefix
		offset int
	}{{netip.MustParsePrefix("203.0.113.0/24"), 0}}, b.data.Bytes(), "Cyclic")
	db, err := OpenBytes(raw)
	if err != nil {
		t.Fatalf("OpenBytes cyclic: %v", err)
	}
	if got := db.LookupLocation(netip.MustParseAddr("203.0.113.1")); !got.IsZero() {
		t.Fatalf("expected zero location for cyclic pointer, got %+v", got)
	}
}

func BenchmarkMMDBLookupLocation(b *testing.B) {
	t := &testing.T{}
	data, usOff, jpOff, _, _, _ := buildCityData(t)
	raw := buildTestMMDB(t, 24, 6, []struct {
		prefix netip.Prefix
		offset int
	}{
		{netip.MustParsePrefix("203.0.113.0/24"), usOff},
		{netip.MustParsePrefix("198.51.100.0/24"), jpOff},
	}, data, "GeoLite2-City")
	db, err := OpenBytes(raw)
	if err != nil {
		b.Fatal(err)
	}
	addr := netip.MustParseAddr("203.0.113.10")
	b.ResetTimer()
	for range b.N {
		if db.LookupLocation(addr).CountryCode != "US" {
			b.Fatal("lookup mismatch")
		}
	}
}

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
