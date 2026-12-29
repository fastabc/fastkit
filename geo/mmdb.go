package geo

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/netip"
)

const (
	mmdbDataSepSize = 16
	mmdbMaxDepth    = 16

	mmdbTypeExtended = 0
	mmdbTypePointer  = 1
	mmdbTypeString   = 2
	mmdbTypeDouble   = 3
	mmdbTypeBytes    = 4
	mmdbTypeUint16   = 5
	mmdbTypeUint32   = 6
	mmdbTypeMap      = 7
	mmdbTypeInt32    = 8
	mmdbTypeUint64   = 9
	mmdbTypeUint128  = 10
	mmdbTypeArray    = 11
	mmdbTypeCache    = 12
	mmdbTypeEnd      = 13
	mmdbTypeBool     = 14
	mmdbTypeFloat    = 15
)

var errMMDBCorrupt = errors.New("geoip: corrupt MMDB database")

type mmdbReader struct {
	tree          []byte
	data          []byte
	nodeCount     uint32
	recordSize    uint16
	nodeByteSize  int
	ipVersion     uint16
	ipv4StartNode uint32
}

func parseMMDB(raw []byte) (*mmdbReader, Metadata, error) {
	start := max(0, len(raw)-mmdbMarkerWindow)
	rel := bytes.LastIndex(raw[start:], mmdbMetadataMarker)
	if rel < 0 {
		return nil, Metadata{}, fmt.Errorf("%w: missing metadata marker", errMMDBCorrupt)
	}
	markerOff := start + rel
	metaBytes := raw[markerOff+len(mmdbMetadataMarker):]
	if len(metaBytes) == 0 {
		return nil, Metadata{}, fmt.Errorf("%w: empty metadata section", errMMDBCorrupt)
	}

	r := &mmdbReader{data: metaBytes}
	major, minor, dbType, buildEpoch, ipVer, nodeCount, recSize, err := r.decodeMetadata()
	if err != nil {
		return nil, Metadata{}, err
	}
	if major != 2 {
		return nil, Metadata{}, fmt.Errorf("%w: unsupported MMDB major version %d.%d", errMMDBCorrupt, major, minor)
	}
	if recSize != 24 && recSize != 28 && recSize != 32 {
		return nil, Metadata{}, fmt.Errorf("%w: unsupported record size %d", errMMDBCorrupt, recSize)
	}
	if ipVer != 4 && ipVer != 6 {
		return nil, Metadata{}, fmt.Errorf("%w: unsupported ip version %d", errMMDBCorrupt, ipVer)
	}
	if nodeCount == 0 {
		return nil, Metadata{}, fmt.Errorf("%w: zero node count", errMMDBCorrupt)
	}

	nodeByteSize := int(recSize) * 2 / 8
	treeSize64 := uint64(nodeCount) * uint64(nodeByteSize)
	if treeSize64+mmdbDataSepSize > uint64(markerOff) {
		return nil, Metadata{}, fmt.Errorf("%w: search tree size %d exceeds file offset %d", errMMDBCorrupt, treeSize64, markerOff)
	}
	treeSize := int(treeSize64)
	r.tree = raw[:treeSize]
	r.data = raw[treeSize+mmdbDataSepSize : markerOff]
	r.nodeCount = nodeCount
	r.recordSize = recSize
	r.nodeByteSize = nodeByteSize
	r.ipVersion = ipVer

	if ipVer == 6 {
		node := uint32(0)
		for range 96 {
			if node >= nodeCount {
				break
			}
			next, ok := r.readNode(node, 0)
			if !ok {
				return nil, Metadata{}, fmt.Errorf("%w: truncated ipv4 start path", errMMDBCorrupt)
			}
			node = next
		}
		r.ipv4StartNode = node
	}

	meta := Metadata{
		Format:       FormatMMDB,
		DatabaseType: dbType,
		BuildEpoch:   buildEpoch,
		IPVersion:    ipVer,
		NodeCount:    nodeCount,
		RecordSize:   recSize,
	}
	return r, meta, nil
}

func (r *mmdbReader) decodeMetadata() (major, minor uint64, dbType string, buildEpoch uint64, ipVer uint16, nodeCount uint32, recSize uint16, err error) {
	typ, size, off, err := r.readCtrl(0)
	if err != nil {
		return 0, 0, "", 0, 0, 0, 0, err
	}
	if typ != mmdbTypeMap {
		return 0, 0, "", 0, 0, 0, 0, fmt.Errorf("%w: metadata root is not a map", errMMDBCorrupt)
	}
	for range size {
		key, next, kerr := r.readStringAt(off, 0)
		if kerr != nil {
			return 0, 0, "", 0, 0, 0, 0, kerr
		}
		off = next
		switch key {
		case "binary_format_major_version":
			v, n, verr := r.readUintAt(off, 0, math.MaxUint16)
			if verr != nil {
				return 0, 0, "", 0, 0, 0, 0, verr
			}
			major, off = v, n
		case "binary_format_minor_version":
			v, n, verr := r.readUintAt(off, 0, math.MaxUint16)
			if verr != nil {
				return 0, 0, "", 0, 0, 0, 0, verr
			}
			minor, off = v, n
		case "database_type":
			v, n, verr := r.readStringAt(off, 0)
			if verr != nil {
				return 0, 0, "", 0, 0, 0, 0, verr
			}
			dbType, off = v, n
		case "build_epoch":
			v, n, verr := r.readUintAt(off, 0, math.MaxUint64)
			if verr != nil {
				return 0, 0, "", 0, 0, 0, 0, verr
			}
			buildEpoch, off = v, n
		case "ip_version":
			v, n, verr := r.readUintAt(off, 0, math.MaxUint16)
			if verr != nil {
				return 0, 0, "", 0, 0, 0, 0, verr
			}
			ipVer, off = uint16(v), n
		case "node_count":
			v, n, verr := r.readUintAt(off, 0, math.MaxUint32)
			if verr != nil {
				return 0, 0, "", 0, 0, 0, 0, verr
			}
			nodeCount, off = uint32(v), n
		case "record_size":
			v, n, verr := r.readUintAt(off, 0, math.MaxUint16)
			if verr != nil {
				return 0, 0, "", 0, 0, 0, 0, verr
			}
			recSize, off = uint16(v), n
		default:
			n, serr := r.skipValue(off, 0)
			if serr != nil {
				return 0, 0, "", 0, 0, 0, 0, serr
			}
			off = n
		}
	}
	return major, minor, dbType, buildEpoch, ipVer, nodeCount, recSize, nil
}

func (r *mmdbReader) readNode(node uint32, bit int) (uint32, bool) {
	off := int(node) * r.nodeByteSize
	if off < 0 || off+r.nodeByteSize > len(r.tree) {
		return 0, false
	}
	b := r.tree[off : off+r.nodeByteSize]
	switch r.recordSize {
	case 24:
		if bit == 0 {
			return uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2]), true
		}
		return uint32(b[3])<<16 | uint32(b[4])<<8 | uint32(b[5]), true
	case 28:
		mid := b[3]
		if bit == 0 {
			return uint32(mid>>4)<<24 | uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2]), true
		}
		return uint32(mid&0x0f)<<24 | uint32(b[4])<<16 | uint32(b[5])<<8 | uint32(b[6]), true
	case 32:
		if bit == 0 {
			return binary.BigEndian.Uint32(b[:4]), true
		}
		return binary.BigEndian.Uint32(b[4:8]), true
	default:
		return 0, false
	}
}

func (r *mmdbReader) lookupDataOffset(addr netip.Addr) (int, bool) {
	var ipBytes []byte
	var node uint32
	if addr.Is4() {
		a4 := addr.As4()
		ipBytes = a4[:]
		if r.ipVersion == 6 {
			node = r.ipv4StartNode
		}
	} else {
		if r.ipVersion != 6 {
			return 0, false
		}
		a16 := addr.As16()
		ipBytes = a16[:]
	}
	for i := range len(ipBytes) * 8 {
		if node >= r.nodeCount {
			break
		}
		bit := int((ipBytes[i>>3] >> uint(7-(i&7))) & 1)
		next, ok := r.readNode(node, bit)
		if !ok {
			return 0, false
		}
		node = next
	}
	if node <= r.nodeCount {
		return 0, false
	}
	dataOff := int(node-r.nodeCount) - mmdbDataSepSize
	if dataOff < 0 || dataOff >= len(r.data) {
		return 0, false
	}
	return dataOff, true
}

func (r *mmdbReader) readCtrl(off int) (typ int, size int, next int, err error) {
	if off < 0 || off >= len(r.data) {
		return 0, 0, 0, errMMDBCorrupt
	}
	ctrl := r.data[off]
	off++
	typ = int(ctrl >> 5)
	if typ == mmdbTypeExtended {
		if off >= len(r.data) {
			return 0, 0, 0, errMMDBCorrupt
		}
		typ = int(r.data[off]) + 7
		off++
	}
	if typ == mmdbTypePointer {
		ptrSize := (ctrl >> 3) & 0x03
		if int(ptrSize)+1 > len(r.data)-off {
			return 0, 0, 0, errMMDBCorrupt
		}
		v := uint32(ctrl & 0x07)
		var ptr uint32
		switch ptrSize {
		case 0:
			ptr = (v << 8) | uint32(r.data[off])
			off++
		case 1:
			ptr = ((v << 16) | uint32(r.data[off])<<8 | uint32(r.data[off+1])) + 2048
			off += 2
		case 2:
			ptr = ((v << 24) | uint32(r.data[off])<<16 | uint32(r.data[off+1])<<8 | uint32(r.data[off+2])) + 526336
			off += 3
		case 3:
			ptr = binary.BigEndian.Uint32(r.data[off : off+4])
			off += 4
		}
		if uint64(ptr) >= uint64(len(r.data)) {
			return 0, 0, 0, errMMDBCorrupt
		}
		return mmdbTypePointer, int(ptr), off, nil
	}

	sz := int(ctrl & 0x1f)
	if typ == mmdbTypeBool {
		return typ, sz, off, nil
	}
	switch sz {
	case 29:
		if off >= len(r.data) {
			return 0, 0, 0, errMMDBCorrupt
		}
		sz = 29 + int(r.data[off])
		off++
	case 30:
		if 2 > len(r.data)-off {
			return 0, 0, 0, errMMDBCorrupt
		}
		sz = 285 + int(binary.BigEndian.Uint16(r.data[off:off+2]))
		off += 2
	case 31:
		if 3 > len(r.data)-off {
			return 0, 0, 0, errMMDBCorrupt
		}
		sz = 65821 + (int(r.data[off])<<16 | int(r.data[off+1])<<8 | int(r.data[off+2]))
		off += 3
	}
	return typ, sz, off, nil
}

func (r *mmdbReader) deref(off, depth int) (typ, size, payloadOff, afterOff int, isPtr bool, err error) {
	if depth > mmdbMaxDepth {
		return 0, 0, 0, 0, false, fmt.Errorf("%w: max pointer depth exceeded", errMMDBCorrupt)
	}
	typ, size, next, err := r.readCtrl(off)
	if err != nil {
		return 0, 0, 0, 0, false, err
	}
	if typ != mmdbTypePointer {
		return typ, size, next, next, false, nil
	}
	// Resolve pointer target while returning `next` so enclosing map/array continues past the pointer.
	tTyp, tSize, tPayload, _, _, err := r.deref(size, depth+1)
	if err != nil {
		return 0, 0, 0, 0, false, err
	}
	return tTyp, tSize, tPayload, next, true, nil
}

// stringBytes returns a borrowed view for internal key comparisons. Values
// that escape the lookup are copied so they cannot pin a retired snapshot.
func (r *mmdbReader) stringBytes(off, depth int) ([]byte, int, error) {
	// Inline short strings dominate schema keys. They need neither pointer
	// resolution nor an extended-length header.
	if uint(off) < uint(len(r.data)) && depth <= mmdbMaxDepth {
		ctrl := r.data[off]
		if ctrl >= mmdbTypeString<<5 && ctrl < mmdbTypeString<<5|29 {
			n := int(ctrl & 31)
			if n > len(r.data)-off-1 {
				return nil, 0, errMMDBCorrupt
			}
			end := off + 1 + n
			return r.data[off+1 : end], end, nil
		}
	}
	typ, size, payload, after, isPtr, err := r.deref(off, depth)
	if err != nil {
		return nil, 0, err
	}
	if typ != mmdbTypeString || size < 0 || size > len(r.data)-payload {
		return nil, 0, errMMDBCorrupt
	}
	if !isPtr {
		after = payload + size
	}
	return r.data[payload : payload+size], after, nil
}

func (r *mmdbReader) readStringAt(off, depth int) (string, int, error) {
	raw, next, err := r.stringBytes(off, depth)
	return string(raw), next, err
}

func (r *mmdbReader) readUintAt(off, depth int, maxValue uint64) (uint64, int, error) {
	typ, size, payload, after, isPtr, err := r.deref(off, depth)
	if err != nil {
		return 0, 0, err
	}
	var width int
	switch typ {
	case mmdbTypeUint16:
		width = 2
	case mmdbTypeUint32:
		width = 4
	case mmdbTypeUint64:
		width = 8
	default:
		return 0, 0, errMMDBCorrupt
	}
	if size < 0 || size > width || size > len(r.data)-payload {
		return 0, 0, errMMDBCorrupt
	}
	var v uint64
	for _, b := range r.data[payload : payload+size] {
		v = (v << 8) | uint64(b)
	}
	if v > maxValue {
		return 0, 0, errMMDBCorrupt
	}
	if isPtr {
		return v, after, nil
	}
	return v, payload + size, nil
}

func (r *mmdbReader) skipValue(off, depth int) (int, error) {
	if depth > mmdbMaxDepth {
		return 0, errMMDBCorrupt
	}
	typ, size, next, err := r.readCtrl(off)
	if err != nil {
		return 0, err
	}
	switch typ {
	case mmdbTypePointer, mmdbTypeBool, mmdbTypeEnd:
		return next, nil
	case mmdbTypeString, mmdbTypeBytes, mmdbTypeDouble, mmdbTypeUint16, mmdbTypeUint32, mmdbTypeInt32, mmdbTypeUint64, mmdbTypeUint128, mmdbTypeFloat:
		if size < 0 || size > len(r.data)-next {
			return 0, errMMDBCorrupt
		}
		return next + size, nil
	case mmdbTypeMap:
		cur := next
		for range size {
			cur, err = r.skipValue(cur, depth+1)
			if err != nil {
				return 0, err
			}
			cur, err = r.skipValue(cur, depth+1)
			if err != nil {
				return 0, err
			}
		}
		return cur, nil
	case mmdbTypeArray:
		cur := next
		for range size {
			cur, err = r.skipValue(cur, depth+1)
			if err != nil {
				return 0, err
			}
		}
		return cur, nil
	case mmdbTypeCache:
		return next, nil
	default:
		return 0, fmt.Errorf("%w: unknown type %d", errMMDBCorrupt, typ)
	}
}

// visit returns the continuation of a fully decoded value, or zero to skip
// an unconsumed value. In particular, a decoded pointer resumes after the
// pointer itself, not after its target.
func (r *mmdbReader) readMapIter(off, depth int, visit func(key []byte, valOff int) (int, error)) (int, error) {
	typ, size, payload, after, isPtr, err := r.deref(off, depth)
	if err != nil {
		return 0, err
	}
	if typ != mmdbTypeMap {
		return 0, errMMDBCorrupt
	}
	cur := payload
	for range size {
		key, valOff, kerr := r.stringBytes(cur, depth+1)
		if kerr != nil {
			return 0, kerr
		}
		cur, err = visit(key, valOff)
		if err == nil && cur == 0 {
			cur, err = r.skipValue(valOff, depth+1)
		}
		if err != nil {
			return 0, err
		}
	}
	if isPtr {
		return after, nil
	}
	return cur, nil
}
