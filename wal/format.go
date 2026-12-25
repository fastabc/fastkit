package wal

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"strconv"
	"strings"
)

const (
	segmentHeaderBytes = 16
	frameHeaderBytes   = 24
	segmentFormatVer   = uint16(1)

	defaultSegmentMaxBytes = 16 << 20
	defaultMaxRecordBytes  = 16 << 20
	hardMaxRecordBytes     = 64 << 20
	defaultGroupMaxBatch   = 64
)

var (
	segmentMagic = [4]byte{'F', 'K', 'W', 'L'}
	crc32cTable  = crc32.MakeTable(crc32.Castagnoli)
)

func encodeSegmentHeader(dst []byte) []byte {
	var hdr [segmentHeaderBytes]byte
	copy(hdr[0:4], segmentMagic[:])
	binary.BigEndian.PutUint16(hdr[4:6], segmentFormatVer)
	binary.BigEndian.PutUint16(hdr[6:8], 0)
	binary.BigEndian.PutUint32(hdr[8:12], 0)
	binary.BigEndian.PutUint32(hdr[12:16], crc32.Checksum(hdr[0:12], crc32cTable))
	return append(dst, hdr[:]...)
}

func validateSegmentHeader(hdr []byte) error {
	if len(hdr) != segmentHeaderBytes {
		return fmt.Errorf("%w: short segment header (%d bytes)", ErrCorrupt, len(hdr))
	}
	if hdr[0] != segmentMagic[0] || hdr[1] != segmentMagic[1] || hdr[2] != segmentMagic[2] || hdr[3] != segmentMagic[3] {
		return fmt.Errorf("%w: invalid segment magic", ErrCorrupt)
	}
	if ver := binary.BigEndian.Uint16(hdr[4:6]); ver != segmentFormatVer {
		return fmt.Errorf("%w: unsupported segment version %d", ErrCorrupt, ver)
	}
	if binary.BigEndian.Uint16(hdr[6:8]) != 0 || binary.BigEndian.Uint32(hdr[8:12]) != 0 {
		return fmt.Errorf("%w: unsupported segment header flags", ErrCorrupt)
	}
	wantCRC := binary.BigEndian.Uint32(hdr[12:16])
	if gotCRC := crc32.Checksum(hdr[0:12], crc32cTable); gotCRC != wantCRC {
		return fmt.Errorf("%w: segment header checksum mismatch", ErrCorrupt)
	}
	return nil
}

func appendEncodedFrame(dst []byte, rec Record) []byte {
	var hdr [frameHeaderBytes]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(len(rec.Payload)))
	binary.BigEndian.PutUint16(hdr[4:6], rec.Flags)
	binary.BigEndian.PutUint16(hdr[6:8], 0)
	binary.BigEndian.PutUint32(hdr[8:12], rec.BatchCount)
	binary.BigEndian.PutUint64(hdr[12:20], rec.Seq)

	crc := crc32.Update(0, crc32cTable, hdr[0:20])
	crc = crc32.Update(crc, crc32cTable, rec.Payload)
	binary.BigEndian.PutUint32(hdr[20:24], crc)

	dst = append(dst, hdr[:]...)
	return append(dst, rec.Payload...)
}

func decodeFrameHeader(hdr []byte, maxRecordBytes int) (payloadLen uint32, rec Record, wantCRC uint32, err error) {
	if len(hdr) != frameHeaderBytes {
		return 0, Record{}, 0, fmt.Errorf("%w: short frame header", ErrCorrupt)
	}
	payloadLen = binary.BigEndian.Uint32(hdr[0:4])
	if int(payloadLen) > maxRecordBytes || uint64(payloadLen) > hardMaxRecordBytes {
		return 0, Record{}, 0, fmt.Errorf("%w: invalid frame payload length %d", ErrCorrupt, payloadLen)
	}
	if binary.BigEndian.Uint16(hdr[6:8]) != 0 {
		return 0, Record{}, 0, fmt.Errorf("%w: non-zero reserved frame header bytes", ErrCorrupt)
	}
	rec = Record{
		Flags:      binary.BigEndian.Uint16(hdr[4:6]),
		BatchCount: binary.BigEndian.Uint32(hdr[8:12]),
		Seq:        binary.BigEndian.Uint64(hdr[12:20]),
	}
	if rec.Seq == 0 {
		return 0, Record{}, 0, fmt.Errorf("%w: zero frame sequence", ErrCorrupt)
	}
	wantCRC = binary.BigEndian.Uint32(hdr[20:24])
	return payloadLen, rec, wantCRC, nil
}

func verifyFrameCRC(hdr []byte, payload []byte, wantCRC uint32) bool {
	crc := crc32.Update(0, crc32cTable, hdr[0:20])
	crc = crc32.Update(crc, crc32cTable, payload)
	return crc == wantCRC
}

func segmentFileName(firstSeq uint64) string {
	return fmt.Sprintf("%016x.wal", firstSeq)
}

func parseSegmentFileName(name string) (uint64, bool) {
	if len(name) != 20 || !strings.HasSuffix(name, ".wal") {
		return 0, false
	}
	hexPart := name[:16]
	for i := range len(hexPart) {
		ch := hexPart[i]
		if !((ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f')) {
			return 0, false
		}
	}
	seq, err := strconv.ParseUint(hexPart, 16, 64)
	if err != nil || seq == 0 {
		return 0, false
	}
	return seq, true
}
