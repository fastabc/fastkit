package geo

import (
	"fmt"
	"net/netip"
)

// GeoIP field 3 is reverse_match. Prefix callbacks, country LPM and
// positive membership tables cannot faithfully represent complements.
func skipGeoIPGroupField(fieldNum, wireType int, b []byte) (int, error) {
	switch fieldNum {
	case 1, 2:
		if wireType != wireBytes {
			return 0, fmt.Errorf("%w: invalid GeoIP group field %d wire type %d", errDatCorrupt, fieldNum, wireType)
		}
	case 3:
		if wireType != wireVarint {
			return 0, fmt.Errorf("%w: invalid reverse_match wire type %d", errDatCorrupt, wireType)
		}
		v, n, err := consumeVarint(b)
		if err != nil {
			return 0, fmt.Errorf("%w: reverse_match: %v", errDatCorrupt, err)
		}
		if v != 0 {
			return 0, errReverseMatch
		}
		return n, nil
	}
	return skipProtoBytes(b, wireType)
}

var errReverseMatch = fmt.Errorf("%w: GeoIP reverse_match groups have no positive prefix representation", ErrUnsupportedFormat)

// A streaming caller must not receive positive prefixes for a complement,
// even if the mode appears after its CIDRs. Skip ordinary record bodies
// without decoding them or buffering the prefixes.
func checkGeoIPStreamGroup(b []byte) error {
	for len(b) > 0 {
		if len(b) >= 2 && b[0] == 0x12 && b[1] < 128 {
			n := 2 + int(b[1])
			if n > len(b) {
				return fmt.Errorf("%w: truncated CIDR", errDatCorrupt)
			}
			b = b[n:]
			continue
		}
		field, wire, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		m, err := skipGeoIPGroupField(field, wire, b)
		if err != nil {
			return err
		}
		b = b[m:]
	}
	return nil
}

func dispatchGeoIPEntry(code string, b []byte, onPrefix func(code string, pfx netip.Prefix)) error {
	for len(b) > 0 {
		fieldNum, wireType, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		if fieldNum == 2 && wireType == wireBytes {
			cidrBytes, m, err := consumeBytes(b)
			if err != nil {
				return err
			}
			b = b[m:]
			pfx, err := parseDatCIDR(cidrBytes)
			if err != nil {
				return err
			}
			if onPrefix != nil {
				onPrefix(code, pfx)
			}
			continue
		}
		m, err := skipGeoIPGroupField(fieldNum, wireType, b)
		if err != nil {
			return err
		}
		b = b[m:]
	}
	return nil
}

func dispatchGeoSiteEntry(tag string, b []byte, onDomain func(tag string, kind uint8, value []byte)) error {
	for len(b) > 0 {
		fieldNum, wireType, n, err := consumeTag(b)
		if err != nil {
			return err
		}
		b = b[n:]
		if fieldNum == 2 && wireType == wireBytes {
			raw, m, err := consumeBytes(b)
			if err != nil {
				return err
			}
			b = b[m:]
			kind, val, err := parseDomainEntryRaw(raw)
			if err != nil {
				return err
			}
			val = trimSpaceBytes(val)
			if len(val) > 0 && onDomain != nil {
				onDomain(tag, kind, val)
			}
			continue
		}
		m, err := skipProtoBytes(b, wireType)
		if err != nil {
			return err
		}
		b = b[m:]
	}
	return nil
}

func parseDatCIDR(b []byte) (netip.Prefix, error) {
	// Standard CIDR records have one address followed by a one-byte mask.
	// Extended records and IPv6 /128 use the general wire decoder.
	if (len(b) == 8 || len(b) == 20) && b[0] == 0x0a && int(b[1]) == len(b)-4 &&
		b[len(b)-2] == 0x10 && b[len(b)-1] < 0x80 {
		return datPrefix(b[2:len(b)-2], uint64(b[len(b)-1]), true)
	}
	var ipBytes []byte
	var prefixLen uint64
	hasPrefix := false
	for len(b) > 0 {
		fieldNum, wireType, n, err := consumeTag(b)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("%w: cidr tag: %v", errDatCorrupt, err)
		}
		b = b[n:]
		switch {
		case fieldNum == 1 && wireType == wireBytes:
			raw, m, err := consumeBytes(b)
			if err != nil {
				return netip.Prefix{}, fmt.Errorf("%w: cidr ip: %v", errDatCorrupt, err)
			}
			b = b[m:]
			ipBytes = raw
		case fieldNum == 2 && wireType == wireVarint:
			v, m, err := consumeVarint(b)
			if err != nil {
				return netip.Prefix{}, fmt.Errorf("%w: cidr prefix", errDatCorrupt)
			}
			b = b[m:]
			prefixLen = v
			hasPrefix = true
		case fieldNum == 1 || fieldNum == 2:
			return netip.Prefix{}, fmt.Errorf("%w: invalid CIDR field %d wire type %d", errDatCorrupt, fieldNum, wireType)
		default:
			m, err := skipProtoBytes(b, wireType)
			if err != nil {
				return netip.Prefix{}, fmt.Errorf("%w: cidr field: %v", errDatCorrupt, err)
			}
			b = b[m:]
		}
	}
	return datPrefix(ipBytes, prefixLen, hasPrefix)
}

func datPrefix(ipBytes []byte, prefixLen uint64, hasPrefix bool) (netip.Prefix, error) {
	addr, ok := netip.AddrFromSlice(ipBytes)
	if !ok {
		return netip.Prefix{}, fmt.Errorf("%w: invalid ip length %d", errDatCorrupt, len(ipBytes))
	}
	// Proto3 omits the default scalar value. Accept a missing mask only
	// for a canonical default route, never widen an incomplete subnet to /0.
	if !hasPrefix && !addr.IsUnspecified() {
		return netip.Prefix{}, fmt.Errorf("%w: missing prefix length", errDatCorrupt)
	}
	if prefixLen > uint64(addr.BitLen()) {
		return netip.Prefix{}, fmt.Errorf("%w: invalid prefix length %d", errDatCorrupt, prefixLen)
	}
	if addr.Is4In6() {
		if prefixLen < 96 {
			return netip.Prefix{}, fmt.Errorf("%w: mapped IPv4 prefix shorter than /96", errDatCorrupt)
		}
		addr = addr.Unmap()
		prefixLen -= 96
	}
	return netip.PrefixFrom(addr, int(prefixLen)).Masked(), nil
}

func parseDomainEntryRaw(b []byte) (uint8, []byte, error) {
	// Common encoding: type followed by a short string, no attributes.
	// Other field orders, multi-byte lengths and extensions use the decoder.
	if len(b) >= 4 && b[0] == 0x08 && b[1] <= DomainTypeFull && b[2] == 0x12 &&
		b[3] < 0x80 && int(b[3]) == len(b)-4 {
		return b[1], b[4:], nil
	}
	var typ uint8
	var val []byte
	for len(b) > 0 {
		fieldNum, wireType, n, err := consumeTag(b)
		if err != nil {
			return 0, nil, err
		}
		b = b[n:]
		switch {
		case fieldNum == 1 && wireType == wireVarint:
			v, m, err := consumeVarint(b)
			if err != nil {
				return 0, nil, err
			}
			b = b[m:]
			if v > uint64(DomainTypeFull) {
				return 0, nil, fmt.Errorf("%w: unknown domain type %d", errDatCorrupt, v)
			}
			typ = uint8(v)
		case fieldNum == 2 && wireType == wireBytes:
			raw, m, err := consumeBytes(b)
			if err != nil {
				return 0, nil, err
			}
			b = b[m:]
			val = raw
		case fieldNum == 1 || fieldNum == 2:
			return 0, nil, fmt.Errorf("%w: invalid domain field %d wire type %d", errDatCorrupt, fieldNum, wireType)
		default:
			m, err := skipProtoBytes(b, wireType)
			if err != nil {
				return 0, nil, err
			}
			b = b[m:]
		}
	}
	return typ, val, nil
}
