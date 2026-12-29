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
	maxProtoField    = (1 << 29) - 1

	// GeoSite domain entry types matching V2Ray/Mihomo protobuf encoding.
	DomainTypePlain      uint8 = 0 // keyword / substring
	DomainTypeRegex      uint8 = 1 // regular expression
	DomainTypeRootDomain uint8 = 2 // domain suffix
	DomainTypeFull       uint8 = 3 // exact domain match
)

var errDatCorrupt = errors.New("geo: corrupt protobuf dat database")

// StreamGeoIPFile scans GeoIP.dat with O(single-country) heap memory, skipping
// unwanted tags via Seek without reading the whole file. Callback codes are
// uppercase. Prefixes are delivered in file order without coalescing.
// Selected reverse_match groups return ErrUnsupportedFormat; no prefix from
// such a group is emitted. Earlier selected groups may already have been sent.
func StreamGeoIPFile(
	path string,
	wanted map[string]struct{},
	onPrefix func(code string, pfx netip.Prefix),
) error {
	normWanted := normalizeWantedMapUpper(wanted)
	_, err := streamDatFile(path, DefaultMaxBytes, normWanted, func(code string, entryBytes []byte) error {
		if onPrefix != nil {
			if err := checkGeoIPStreamGroup(entryBytes); err != nil {
				return err
			}
		}
		return dispatchGeoIPEntry(code, entryBytes, onPrefix)
	})
	return err
}

// StreamGeoSiteFile scans GeoSite.dat with O(single-category) heap memory,
// skipping unwanted categories via Seek without reading the whole file.
// Callback tags are uppercase. Values are trimmed, case-preserving views
// into a reused buffer and must be copied if retained after the callback.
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
	f, info, err := openRegularFile(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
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
		if fieldNum == 0 || fieldNum > maxProtoField {
			return 0, fmt.Errorf("%w: invalid field number %d", errDatCorrupt, fieldNum)
		}
		if fieldNum != 1 || wireType != wireBytes {
			if err := reader.skipField(wireType); err != nil {
				return 0, fmt.Errorf("%w: stream skip field: %w", errDatCorrupt, err)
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
				tmp, allocated := upperBytesInto(tagBuf[:], rawCode)
				if tmp == "" {
					return 0, fmt.Errorf("%w: empty country_code", errDatCorrupt)
				}
				if _, keep := wanted[tmp]; !keep {
					if err := reader.skip(entryLen); err != nil {
						return 0, fmt.Errorf("%w: stream skip entry: %w", errDatCorrupt, err)
					}
					continue
				}
				if allocated {
					upperTag = tmp
				} else {
					upperTag = string(tagBuf[:len(tmp)])
				}
			}
		}

		// Only materialized groups need to fit the per-entry memory limit.
		if entryLen > uint64(maxDatEntryBytes) {
			return 0, fmt.Errorf("%w: oversized entry (%d bytes)", errDatCorrupt, entryLen)
		}
		need := int(entryLen)
		if cap(entryBuf) < need {
			entryBuf = make([]byte, need)
		} else {
			entryBuf = entryBuf[:need]
		}
		if _, err := io.ReadFull(reader.buffer, entryBuf); err != nil {
			return 0, fmt.Errorf("%w: stream read entry: %w", errDatCorrupt, err)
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
			if upperTag == "" {
				return 0, fmt.Errorf("%w: empty country_code", errDatCorrupt)
			}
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
	if totalEntries == 0 {
		return 0, fmt.Errorf("%w: no groups", errDatCorrupt)
	}
	return totalEntries, nil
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
		return fmt.Errorf("%w: truncated stream entry (%d > %d): %w", errDatCorrupt, n, r.remaining(), io.ErrUnexpectedEOF)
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
	// Seek can succeed beyond EOF if the file shrank after Stat. Read the
	// final byte of the skipped span, even when it is the last group.
	rest := int64(n-buffered) - 1
	if _, err := r.file.Seek(rest, io.SeekCurrent); err != nil {
		return err
	}
	r.source.N -= rest
	r.buffer.Reset(&r.source)
	_, err := r.buffer.ReadByte()
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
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
	if v>>3 == 0 || v>>3 > maxProtoField {
		return 0, 0, 0, errors.New("invalid field number")
	}
	return int(v >> 3), int(v & 0x7), m, nil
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
		return strings.ToUpper(strings.TrimSpace(string(trimmed))), true
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c >= 0x80 {
			return strings.ToUpper(strings.TrimSpace(string(trimmed))), true
		}
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		buf[i] = c
	}
	return unsafe.String(&buf[0], len(trimmed)), false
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
