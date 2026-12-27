package bbolt

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

var (
	bucketMeta         = []byte("_meta")
	bucketObjects      = []byte("objects")
	bucketObjMeta      = []byte("obj_meta")
	bucketObjLeases    = []byte("obj_leases")
	bucketObjLeaseKeys = []byte("obj_lease_keys")
	bucketNamedLeases  = []byte("named_leases")

	metaSchemaKey = []byte("schema_version")
	metaRevKey    = []byte("revision")
	metaLeaseSeq  = []byte("next_lease_id")

	currentSchemaVersion = []byte("1")
	errCorruptRecord     = errors.New("objstore/bbolt: corrupt stored record")
)

// encodeObjectKey encodes (Scope, Kind, Name) with NUL separators.
// objstore.Key.Validate forbids ASCII control characters (< 0x20), so 0x00
// never appears in any component and raw B+Tree lexicographic order matches
// objstore.SortObjects identically.
func encodeObjectKey(k objstore.Key) []byte {
	k = k.Normalized()
	buf := make([]byte, 0, len(k.Scope)+len(k.Kind)+len(k.Name)+2)
	buf = append(buf, k.Scope...)
	buf = append(buf, 0x00)
	buf = append(buf, k.Kind...)
	buf = append(buf, 0x00)
	buf = append(buf, k.Name...)
	return buf
}

func decodeObjectKey(raw []byte) (objstore.Key, bool) {
	i1 := bytes.IndexByte(raw, 0x00)
	if i1 <= 0 {
		return objstore.Key{}, false
	}
	rest := raw[i1+1:]
	i2 := bytes.IndexByte(rest, 0x00)
	if i2 <= 0 || i2+1 >= len(rest) {
		return objstore.Key{}, false
	}
	return objstore.Key{
		Scope: string(raw[:i1]),
		Kind:  string(rest[:i2]),
		Name:  string(rest[i2+1:]),
	}, true
}

func rangeSeekPrefix(r objstore.Range) []byte {
	if r.Scope == "" {
		return nil
	}
	buf := make([]byte, 0, len(r.Scope)+len(r.Kind)+len(r.NamePrefix)+2)
	buf = append(buf, r.Scope...)
	buf = append(buf, 0x00)
	if r.Kind == "" {
		return buf
	}
	buf = append(buf, r.Kind...)
	buf = append(buf, 0x00)
	if r.NamePrefix != "" {
		buf = append(buf, r.NamePrefix...)
	}
	return buf
}

func encodeInt64BE(v int64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(v))
	return b[:]
}

func decodeInt64BE(raw []byte) (int64, error) {
	if len(raw) != 8 {
		return 0, errCorruptRecord
	}
	return int64(binary.BigEndian.Uint64(raw)), nil
}

func encodeLeaseKeyLink(id objstore.LeaseID, encodedObjKey []byte) []byte {
	buf := make([]byte, 8+len(encodedObjKey))
	binary.BigEndian.PutUint64(buf[:8], uint64(id))
	copy(buf[8:], encodedObjKey)
	return buf
}

type storedMeta struct {
	Revision      int64             `json:"rev"`
	UpdatedAtNano int64             `json:"ts"`
	Lease         objstore.LeaseID  `json:"lease,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
}

func encodeMeta(m objstore.ObjectMeta) ([]byte, error) {
	return json.Marshal(storedMeta{
		Revision:      m.Revision,
		UpdatedAtNano: m.UpdatedAt.UTC().UnixNano(),
		Lease:         m.Lease,
		Labels:        m.Labels,
	})
}

func decodeMeta(k objstore.Key, raw []byte) (objstore.ObjectMeta, error) {
	var sm storedMeta
	if err := json.Unmarshal(raw, &sm); err != nil {
		return objstore.ObjectMeta{}, errCorruptRecord
	}
	return objstore.ObjectMeta{
		Key:       k,
		Revision:  sm.Revision,
		UpdatedAt: time.Unix(0, sm.UpdatedAtNano).UTC(),
		Lease:     sm.Lease,
		Labels:    sm.Labels,
	}, nil
}

// encodeObjectRecord packs [4-byte BE metaLen][metaJSON][rawData] so Data is
// stored without base64 expansion and metadata can be sliced independently.
func encodeObjectRecord(metaBytes, data []byte) []byte {
	buf := make([]byte, 4+len(metaBytes)+len(data))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(metaBytes)))
	copy(buf[4:], metaBytes)
	copy(buf[4+len(metaBytes):], data)
	return buf
}

func decodeObjectRecord(k objstore.Key, raw []byte) (objstore.Object, error) {
	if len(raw) < 4 {
		return objstore.Object{}, errCorruptRecord
	}
	metaLen := int(binary.BigEndian.Uint32(raw[:4]))
	if metaLen < 0 || 4+metaLen > len(raw) {
		return objstore.Object{}, errCorruptRecord
	}
	meta, err := decodeMeta(k, raw[4:4+metaLen])
	if err != nil {
		return objstore.Object{}, err
	}
	dataSlice := raw[4+metaLen:]
	var dataCopy []byte
	if len(dataSlice) > 0 {
		dataCopy = append([]byte(nil), dataSlice...)
	}
	return objstore.Object{
		Key:       meta.Key,
		Revision:  meta.Revision,
		UpdatedAt: meta.UpdatedAt,
		Labels:    meta.Labels,
		Lease:     meta.Lease,
		Data:      dataCopy,
	}, nil
}

type storedObjLease struct {
	TTLNano       int64 `json:"ttl"`
	ExpiresAtNano int64 `json:"exp"`
}

func encodeObjLease(ttl time.Duration, expiresAt time.Time) ([]byte, error) {
	return json.Marshal(storedObjLease{
		TTLNano:       int64(ttl),
		ExpiresAtNano: expiresAt.UTC().UnixNano(),
	})
}

func decodeObjLease(raw []byte) (time.Duration, time.Time, error) {
	var sl storedObjLease
	if err := json.Unmarshal(raw, &sl); err != nil {
		return 0, time.Time{}, errCorruptRecord
	}
	return time.Duration(sl.TTLNano), time.Unix(0, sl.ExpiresAtNano).UTC(), nil
}

type storedNamedLease struct {
	Name          string `json:"name"`
	Holder        string `json:"holder"`
	Metadata      string `json:"meta,omitempty"`
	Token         int64  `json:"token"`
	ExpiresAtNano int64  `json:"exp"`
	UpdatedAtNano int64  `json:"upd"`
}

func encodeNamedLease(l objstore.Lease) ([]byte, error) {
	return json.Marshal(storedNamedLease{
		Name:          l.Name,
		Holder:        l.Holder,
		Metadata:      l.Metadata,
		Token:         l.Token,
		ExpiresAtNano: l.ExpiresAt.UTC().UnixNano(),
		UpdatedAtNano: l.UpdatedAt.UTC().UnixNano(),
	})
}

func decodeNamedLease(raw []byte) (objstore.Lease, error) {
	var sl storedNamedLease
	if err := json.Unmarshal(raw, &sl); err != nil {
		return objstore.Lease{}, errCorruptRecord
	}
	return objstore.Lease{
		Name:      sl.Name,
		Holder:    sl.Holder,
		Metadata:  sl.Metadata,
		Token:     sl.Token,
		ExpiresAt: time.Unix(0, sl.ExpiresAtNano).UTC(),
		UpdatedAt: time.Unix(0, sl.UpdatedAtNano).UTC(),
	}, nil
}
