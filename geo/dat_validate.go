package geo

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
)

// validateProtoListFile checks the downloaded kind before replacing a working
// database. GeoIP and GeoSite have identical list and group envelopes. Only
// the nested records distinguish CIDRs from domains.
func validateProtoListFile(path, kind string) error {
	f, info, err := openRegularFile(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	v := datValidator{datFileReader: newDatFileReader(f, info.Size()), site: kind == "geosite"}
	if err := v.list(); err != nil {
		return fmt.Errorf("%s: %w: %w", kind, errDatCorrupt, err)
	}
	return nil
}

type datValidator struct {
	*datFileReader
	site bool
}

// end is the number of bytes that must remain after the enclosing message.
// Reading a field header may cross a boundary, but such a header is rejected
// before consuming the value. No allocation is proportional to a wire length.
func (v *datValidator) field(end int64) (number int, wire int, value uint64, err error) {
	tag, err := binary.ReadUvarint(v.buffer)
	if err != nil {
		return 0, 0, 0, err
	}
	if tag>>3 == 0 || tag>>3 > maxProtoField {
		return 0, 0, 0, fmt.Errorf("invalid field number %d", tag>>3)
	}
	number, wire = int(tag>>3), int(tag&7)
	switch wire {
	case wireVarint, wireBytes:
		value, err = binary.ReadUvarint(v.buffer)
		if err != nil {
			return 0, 0, 0, err
		}
	case wireFixed32:
		value = 4
	case wireFixed64:
		value = 8
	default:
		return 0, 0, 0, fmt.Errorf("unsupported wire type %d", wire)
	}
	left := v.remaining() - end
	if left < 0 || (wire != wireVarint && value > uint64(left)) {
		return 0, 0, 0, io.ErrUnexpectedEOF
	}
	if wire == wireBytes && value > maxDatEntryBytes {
		return 0, 0, 0, fmt.Errorf("oversized field (%d bytes)", value)
	}
	return number, wire, value, nil
}

func (v *datValidator) discard(wire int, value uint64) error {
	if wire == wireVarint {
		return nil
	}
	_, err := v.buffer.Discard(int(value))
	return err
}

func (v *datValidator) text(n int) error {
	for n > 0 {
		chunk, err := v.buffer.Peek(min(n, v.buffer.Size()))
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(chunk)) > 0 {
			_, err = v.buffer.Discard(n)
			return err
		}
		n -= len(chunk)
		if _, err := v.buffer.Discard(len(chunk)); err != nil {
			return err
		}
	}
	return fmt.Errorf("empty text field")
}

func (v *datValidator) list() error {
	groups := 0
	for v.remaining() > 0 {
		num, wire, n, err := v.field(0)
		if err != nil {
			return err
		}
		if num == 1 && wire == wireBytes {
			if err := v.group(v.remaining() - int64(n)); err != nil {
				return err
			}
			groups++
		} else if err := v.discard(wire, n); err != nil {
			return err
		}
	}
	if groups == 0 {
		return fmt.Errorf("no groups")
	}
	return nil
}

func (v *datValidator) group(end int64) error {
	hasCode := false
	for v.remaining() > end {
		num, wire, n, err := v.field(end)
		if err != nil {
			return err
		}
		if (num == 1 || num == 2) && wire != wireBytes {
			return fmt.Errorf("invalid group field %d wire type %d", num, wire)
		}
		switch num {
		case 1:
			if err := v.text(int(n)); err != nil {
				return fmt.Errorf("group code: %w", err)
			}
			hasCode = true
		case 2:
			if err := v.record(int(n)); err != nil {
				return err
			}
		default:
			if !v.site && num == 3 {
				if wire != wireVarint {
					return fmt.Errorf("invalid reverse_match wire type %d", wire)
				}
				if n != 0 {
					return errReverseMatch
				}
			}
			if err := v.discard(wire, n); err != nil {
				return err
			}
		}
	}
	if !hasCode {
		return fmt.Errorf("missing group code")
	}
	return nil
}

func (v *datValidator) record(n int) error {
	if n > v.buffer.Size() {
		return v.largeRecord(v.remaining() - int64(n))
	}
	// Borrow the reader buffer for ordinary records. Reuse the actual
	// decoders without building tables, copying strings or compiling regexes.
	raw, err := v.buffer.Peek(n)
	if err != nil {
		return err
	}
	if v.site {
		_, val, err := parseDomainEntryRaw(raw)
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(val)) == 0 {
			return fmt.Errorf("missing domain value")
		}
	} else if _, err := parseDatCIDR(raw); err != nil {
		return err
	}
	_, err = v.buffer.Discard(n)
	return err
}

// Large attributes and unknown fields may exceed the read buffer. Retain
// only the address and scalar fields while walking the message in place.
func (v *datValidator) largeRecord(end int64) error {
	var ip [16]byte
	var addr []byte
	var mask uint64
	var hasMask, hasValue bool
	for v.remaining() > end {
		num, wire, n, err := v.field(end)
		if err != nil {
			return err
		}
		switch {
		case !v.site && num == 1 && wire == wireBytes:
			if n != 4 && n != 16 {
				return fmt.Errorf("invalid IP length %d", n)
			}
			raw, err := v.buffer.Peek(int(n))
			if err != nil {
				return err
			}
			addr = ip[:n]
			copy(addr, raw)
		case !v.site && num == 2 && wire == wireVarint:
			mask, hasMask = n, true
		case v.site && num == 1 && wire == wireVarint:
			if n > uint64(DomainTypeFull) {
				return fmt.Errorf("unknown domain type %d", n)
			}
		case v.site && num == 2 && wire == wireBytes:
			if err := v.text(int(n)); err != nil {
				return err
			}
			hasValue = true
			continue
		case num == 1 || num == 2:
			return fmt.Errorf("invalid record field %d wire type %d", num, wire)
		}
		if err := v.discard(wire, n); err != nil {
			return err
		}
	}
	if !v.site {
		_, err := datPrefix(addr, mask, hasMask)
		return err
	}
	if !hasValue {
		return fmt.Errorf("missing domain value")
	}
	return nil
}
