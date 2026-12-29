package geo

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"strings"
	"unsafe"
)

const (
	wireVarint  = 0
	wireFixed64 = 1
	wireBytes   = 2
	wireFixed32 = 5

	maxDatEntryBytes = 64 << 20

	// GeoSite domain entry types matching V2Ray/Mihomo protobuf encoding.
	DomainTypePlain      uint8 = 0 // keyword / substring
	DomainTypeRegex      uint8 = 1 // regular expression
	DomainTypeRootDomain uint8 = 2 // domain suffix
	DomainTypeFull       uint8 = 3 // exact domain match
)

var errDatCorrupt = errors.New("geo: corrupt protobuf dat database")

// StreamGeoIPFile scans GeoIP.dat with O(single-country) heap memory, skipping
// unwanted tags via Seek without reading the whole file.
func StreamGeoIPFile(
	path string,
	wanted map[string]struct{},
	onPrefix func(code string, pfx netip.Prefix),
) error {
	normWanted := normalizeWantedMapUpper(wanted)
	_, err := streamDatFile(path, DefaultMaxBytes, normWanted, func(code string, entryBytes []byte) error {
		return dispatchGeoIPEntry(code, entryBytes, onPrefix)
	})
	return err
}

// StreamGeoSiteFile scans GeoSite.dat with O(single-category) heap memory,
// skipping unwanted categories via Seek without reading the whole file.
func StreamGeoSiteFile(
	path string,
	wanted map[string]struct{},
	onDomain func(tag string, kind uint8, value []byte),
) error {
	normWanted := normalizeWantedMapUpper(wanted)
	_, err := streamDatFile(path, DefaultMaxBytes, normWanted, func(tag string, entryBytes []byte) error {
		return dispatchGeoSiteEntry(tag, entryBytes, onDomain)
	})
	return err
}

func normalizeWantedMapUpper(wanted map[string]struct{}) map[string]struct{} {
	if len(wanted) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(wanted))
	for k := range wanted {
		if tag := strings.ToUpper(strings.TrimSpace(k)); tag != "" {
			out[tag] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func streamDatFile(
	path string,
	maxBytes int64,
	wanted map[string]struct{},
	onEntry func(tag string, entryBytes []byte) error,
) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("geo: open %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("geo: stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("geo: %s is not a regular file", path)
	}
	size := info.Size()
	if maxBytes > 0 && size > maxBytes {
		return 0, fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrSizeLimit, path, size, maxBytes)
	}
	return streamDatOpenFile(f, size, wanted, onEntry)
}

func streamDatOpenFile(
	f *os.File,
	fileSize int64,
	wanted map[string]struct{},
	onEntry func(tag string, entryBytes []byte) error,
) (int, error) {
	reader := newDatFileReader(f, fileSize)
	totalEntries := 0
	var entryBuf []byte
	var tagBuf [64]byte

	for reader.remaining() > 0 {
		tag, err := binary.ReadUvarint(reader.buffer)
		if err == io.EOF {
			if reader.remaining() != 0 {
				return 0, io.ErrUnexpectedEOF
			}
			break
		}
		if err != nil {
			return 0, fmt.Errorf("%w: stream tag: %v", errDatCorrupt, err)
		}
		fieldNum := tag >> 3
		wireType := int(tag & 0x7)
		if fieldNum == 0 {
			return 0, fmt.Errorf("%w: invalid field number 0", errDatCorrupt)
		}
		if fieldNum != 1 || wireType != wireBytes {
			if err := reader.skipField(wireType); err != nil {
				return 0, fmt.Errorf("%w: stream skip field: %v", errDatCorrupt, err)
			}
			continue
		}
		entryLen, err := binary.ReadUvarint(reader.buffer)
		if err != nil {
			return 0, fmt.Errorf("%w: stream entry len: %v", errDatCorrupt, err)
		}
		if err := reader.checkSpan(entryLen); err != nil {
			return 0, err
		}
		if entryLen > uint64(maxDatEntryBytes) {
			return 0, fmt.Errorf("%w: oversized entry (%d bytes)", errDatCorrupt, entryLen)
		}
		totalEntries++

		var upperTag string
		hasTag := false
		if len(wanted) > 0 {
			headLen := int(min(entryLen, 128))
			head, herr := reader.buffer.Peek(headLen)
			if herr != nil && herr != io.EOF && herr != bufio.ErrBufferFull {
				return 0, fmt.Errorf("%w: stream peek: %v", errDatCorrupt, herr)
			}
			if rawCode, ok := peekFirstField1Bytes(head); ok {
				hasTag = true
				tmp, _ := upperBytesInto(tagBuf[:], rawCode)
				if _, keep := wanted[tmp]; !keep {
					if err := reader.skip(entryLen); err != nil {
						return 0, fmt.Errorf("%w: stream skip entry: %v", errDatCorrupt, err)
					}
					continue
				}
				upperTag = strings.TrimSpace(strings.ToUpper(string(rawCode)))
			}
		}

		need := int(entryLen)
		if cap(entryBuf) < need {
			entryBuf = make([]byte, need)
		} else {
			entryBuf = entryBuf[:need]
		}
		if _, err := io.ReadFull(reader.buffer, entryBuf); err != nil {
			return 0, fmt.Errorf("%w: stream read entry: %v", errDatCorrupt, err)
		}
		if !hasTag {
			rawCode, found, ferr := findFirstField1Bytes(entryBuf)
			if ferr != nil {
				return 0, ferr
			}
			if !found {
				return 0, fmt.Errorf("%w: entry missing country_code", errDatCorrupt)
			}
			upperTag = strings.ToUpper(strings.TrimSpace(string(rawCode)))
			if len(wanted) > 0 {
				if _, keep := wanted[upperTag]; !keep {
					continue
				}
			}
		}
		if onEntry != nil {
			if err := onEntry(upperTag, entryBuf); err != nil {
				return 0, err
			}
		}
	}
	return totalEntries, nil
}

// validateProtoListFile verifies that path is a structurally valid GeoIPList or
// GeoSiteList protobuf archive containing at least one non-empty entry, using
// O(1) heap memory rather than materializing tables in RAM.
func validateProtoListFile(path string, kind string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	outerBR := bufio.NewReaderSize(f, 16<<10)
	innerBR := bufio.NewReaderSize(io.LimitReader(f, 0), 4096)
	validEntries := 0

	for {
		tag, err := binary.ReadUvarint(outerBR)
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("%s: invalid list tag: %w", kind, err)
		}
		fieldNum := int(tag >> 3)
		wireType := int(tag & 0x7)
		if fieldNum == 0 {
			return fmt.Errorf("%s: invalid zero field number", kind)
		}
		if fieldNum == 1 && wireType == wireBytes {
			entryLen, err := binary.ReadUvarint(outerBR)
			if err != nil {
				return fmt.Errorf("%s: invalid entry length: %w", kind, err)
			}
			if entryLen > uint64(maxDatEntryBytes) {
				return fmt.Errorf("%s: oversized entry (%d bytes)", kind, entryLen)
			}
			lim := &io.LimitedReader{R: outerBR, N: int64(entryLen)}
			innerBR.Reset(lim)
			hasCode := false
			for {
				itag, ierr := binary.ReadUvarint(innerBR)
				if ierr == io.EOF {
					break
				}
				if ierr != nil {
					return fmt.Errorf("%s: invalid entry field tag: %w", kind, ierr)
				}
				ifNum := int(itag >> 3)
				iwType := int(itag & 0x7)
				if ifNum == 0 {
					return fmt.Errorf("%s: invalid inner field number 0", kind)
				}
				if ifNum == 1 && iwType == wireBytes {
					codeLen, cerr := binary.ReadUvarint(innerBR)
					if cerr != nil {
						return fmt.Errorf("%s: invalid code length: %w", kind, cerr)
					}
					if codeLen > 0 {
						hasCode = true
					}
					if _, derr := io.CopyN(io.Discard, innerBR, int64(codeLen)); derr != nil {
						return fmt.Errorf("%s: truncated code bytes: %w", kind, derr)
					}
					continue
				}
				if serr := skipProtoStreamField(innerBR, iwType); serr != nil {
					return fmt.Errorf("%s: invalid entry payload: %w", kind, serr)
				}
			}
			if lim.N != 0 {
				return fmt.Errorf("%s: truncated entry (%d unread bytes)", kind, lim.N)
			}
			if hasCode {
				validEntries++
			}
			continue
		}
		if err := skipProtoStreamField(outerBR, wireType); err != nil {
			return fmt.Errorf("%s: skip top-level field: %w", kind, err)
		}
	}
	if validEntries == 0 {
		return fmt.Errorf("%s: file contains no valid entries", kind)
	}
	return nil
}

func skipProtoStreamField(r *bufio.Reader, wireType int) error {
	switch wireType {
	case wireVarint:
		_, err := binary.ReadUvarint(r)
		return err
	case wireFixed64:
		_, err := io.CopyN(io.Discard, r, 8)
		return err
	case wireFixed32:
		_, err := io.CopyN(io.Discard, r, 4)
		return err
	case wireBytes:
		l, err := binary.ReadUvarint(r)
		if err != nil {
			return err
		}
		if l > uint64(maxDatEntryBytes) {
			return fmt.Errorf("oversized bytes field (%d)", l)
		}
		_, err = io.CopyN(io.Discard, r, int64(l))
		return err
	default:
		return fmt.Errorf("unsupported protobuf wire type %d", wireType)
	}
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
			pfx, ok, err := parseDatCIDR(cidrBytes)
			if err != nil {
				return err
			}
			if ok && onPrefix != nil {
				onPrefix(code, pfx)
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
			if len(val) > 0 && onDomain != nil {
				onDomain(tag, uint8(kind), val)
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

func parseDatCIDR(b []byte) (netip.Prefix, bool, error) {
	var ipBytes []byte
	var prefixLen uint64
	hasPrefix := false
	for len(b) > 0 {
		fieldNum, wireType, n, err := consumeTag(b)
		if err != nil {
			return netip.Prefix{}, false, fmt.Errorf("%w: cidr tag: %v", errDatCorrupt, err)
		}
		b = b[n:]
		switch {
		case fieldNum == 1 && wireType == wireBytes:
			raw, m, err := consumeBytes(b)
			if err != nil {
				return netip.Prefix{}, false, fmt.Errorf("%w: cidr ip: %v", errDatCorrupt, err)
			}
			b = b[m:]
			ipBytes = raw
		case fieldNum == 2 && wireType == wireVarint:
			v, m, err := consumeVarint(b)
			if err != nil {
				return netip.Prefix{}, false, fmt.Errorf("%w: cidr prefix", errDatCorrupt)
			}
			b = b[m:]
			prefixLen = v
			hasPrefix = true
		default:
			m, err := skipProtoBytes(b, wireType)
			if err != nil {
				return netip.Prefix{}, false, fmt.Errorf("%w: cidr field: %v", errDatCorrupt, err)
			}
			b = b[m:]
		}
	}
	if len(ipBytes) != 4 && len(ipBytes) != 16 {
		return netip.Prefix{}, false, fmt.Errorf("%w: invalid ip length %d", errDatCorrupt, len(ipBytes))
	}
	if !hasPrefix {
		return netip.Prefix{}, false, nil
	}
	maxBits := uint64(len(ipBytes) * 8)
	if prefixLen > maxBits {
		return netip.Prefix{}, false, fmt.Errorf("%w: invalid prefix length %d", errDatCorrupt, prefixLen)
	}
	addr, ok := netip.AddrFromSlice(ipBytes)
	if !ok {
		return netip.Prefix{}, false, nil
	}
	addr = addr.Unmap()
	bits := int(prefixLen)
	if len(ipBytes) == 16 && addr.Is4() {
		if bits < 96 {
			bits = 0
		} else {
			bits -= 96
		}
	}
	return netip.PrefixFrom(addr, bits).Masked(), true, nil
}

func parseDomainEntryRaw(b []byte) (int, []byte, error) {
	var typ int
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
			typ = int(v)
		case fieldNum == 2 && wireType == wireBytes:
			raw, m, err := consumeBytes(b)
			if err != nil {
				return 0, nil, err
			}
			b = b[m:]
			val = raw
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

type datFileReader struct {
	file   *os.File
	source io.LimitedReader
	buffer *bufio.Reader
}

func newDatFileReader(f *os.File, size int64) *datFileReader {
	r := &datFileReader{
		file:   f,
		source: io.LimitedReader{R: f, N: size},
	}
	r.buffer = bufio.NewReaderSize(&r.source, 32<<10)
	return r
}

func (r *datFileReader) remaining() int64 {
	return r.source.N + int64(r.buffer.Buffered())
}

func (r *datFileReader) checkSpan(n uint64) error {
	if n > uint64(r.remaining()) {
		return fmt.Errorf("%w: truncated stream entry (%d > %d)", errDatCorrupt, n, r.remaining())
	}
	return nil
}

func (r *datFileReader) skip(n uint64) error {
	if err := r.checkSpan(n); err != nil {
		return err
	}
	buffered := uint64(r.buffer.Buffered())
	if n <= buffered {
		_, err := r.buffer.Discard(int(n))
		return err
	}
	if _, err := r.buffer.Discard(int(buffered)); err != nil {
		return err
	}
	rest := int64(n - buffered)
	if _, err := r.file.Seek(rest, io.SeekCurrent); err != nil {
		return err
	}
	r.source.N -= rest
	r.buffer.Reset(&r.source)
	return nil
}

func (r *datFileReader) skipField(wireType int) error {
	switch wireType {
	case wireVarint:
		_, err := binary.ReadUvarint(r.buffer)
		return err
	case wireFixed64:
		return r.skip(8)
	case wireFixed32:
		return r.skip(4)
	case wireBytes:
		n, err := binary.ReadUvarint(r.buffer)
		if err != nil {
			return err
		}
		return r.skip(n)
	default:
		return fmt.Errorf("%w: unsupported wire type %d", errDatCorrupt, wireType)
	}
}

func peekFirstField1Bytes(head []byte) ([]byte, bool) {
	if len(head) == 0 {
		return nil, false
	}
	tag, n := binary.Uvarint(head)
	if n <= 0 || tag>>3 != 1 || tag&0x7 != wireBytes {
		return nil, false
	}
	head = head[n:]
	l, m := binary.Uvarint(head)
	if m <= 0 || l > uint64(len(head)-m) {
		return nil, false
	}
	return head[m : m+int(l)], true
}

func findFirstField1Bytes(b []byte) ([]byte, bool, error) {
	for len(b) > 0 {
		fieldNum, wireType, n, err := consumeTag(b)
		if err != nil {
			return nil, false, fmt.Errorf("%w: entry tag: %v", errDatCorrupt, err)
		}
		b = b[n:]
		if fieldNum == 1 && wireType == wireBytes {
			raw, _, err := consumeBytes(b)
			if err != nil {
				return nil, false, fmt.Errorf("%w: country_code bytes: %v", errDatCorrupt, err)
			}
			return raw, true, nil
		}
		m, err := skipProtoBytes(b, wireType)
		if err != nil {
			return nil, false, fmt.Errorf("%w: skip field: %v", errDatCorrupt, err)
		}
		b = b[m:]
	}
	return nil, false, nil
}

func consumeTag(b []byte) (fieldNum int, wireType int, n int, err error) {
	v, m := binary.Uvarint(b)
	if m <= 0 {
		return 0, 0, 0, errors.New("invalid varint tag")
	}
	fieldNum = int(v >> 3)
	wireType = int(v & 0x7)
	if fieldNum <= 0 {
		return 0, 0, 0, errors.New("zero field number")
	}
	return fieldNum, wireType, m, nil
}

func consumeVarint(b []byte) (uint64, int, error) {
	v, m := binary.Uvarint(b)
	if m <= 0 {
		return 0, 0, errors.New("invalid varint")
	}
	return v, m, nil
}

func consumeBytes(b []byte) ([]byte, int, error) {
	l, m := binary.Uvarint(b)
	if m <= 0 || l > uint64(len(b)-m) {
		return nil, 0, errors.New("truncated length-delimited field")
	}
	end := m + int(l)
	return b[m:end], end, nil
}

func skipProtoBytes(b []byte, wireType int) (int, error) {
	switch wireType {
	case wireVarint:
		_, m := binary.Uvarint(b)
		if m <= 0 {
			return 0, errors.New("truncated varint")
		}
		return m, nil
	case wireFixed64:
		if len(b) < 8 {
			return 0, errors.New("truncated fixed64")
		}
		return 8, nil
	case wireFixed32:
		if len(b) < 4 {
			return 0, errors.New("truncated fixed32")
		}
		return 4, nil
	case wireBytes:
		_, m, err := consumeBytes(b)
		return m, err
	default:
		return 0, fmt.Errorf("unsupported wire type %d", wireType)
	}
}

func upperBytesInto(buf []byte, raw []byte) (s string, allocated bool) {
	trimmed := trimSpaceBytes(raw)
	if len(trimmed) == 0 {
		return "", false
	}
	if len(trimmed) > len(buf) {
		return strings.ToUpper(string(trimmed)), true
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c >= 0x80 {
			return strings.ToUpper(string(trimmed)), true
		}
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		buf[i] = c
	}
	return unsafe.String(&buf[0], len(trimmed)), false
}

func lowerBytesInto(buf []byte, raw []byte) (s string, allocated bool) {
	if len(raw) > len(buf) {
		return strings.ToLower(string(raw)), true
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c >= 0x80 {
			return strings.ToLower(string(raw)), true
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	if len(raw) == 0 {
		return "", false
	}
	return unsafe.String(&buf[0], len(raw)), false
}

func trimSpaceBytes(b []byte) []byte {
	start := 0
	for start < len(b) && isASCIISpace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isASCIISpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}
