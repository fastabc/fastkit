package etcd

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"time"
)

// Binary object frame FKO1 layout:
//
//	[4B magic "FKO1"][4B metaJSONLen][meta JSON (UpdatedAt, Labels)][raw Object.Data bytes]
//
// Storing Object.Data raw avoids JSON base64 bloat (+33%) and lets ListMeta
// slice and parse only the header metadata without scanning Data.
var objectFrameMagic = [4]byte{'F', 'K', 'O', '1'}

func encodeStoredObject(updatedAt time.Time, labels map[string]string, data []byte) ([]byte, error) {
	metaBytes, err := json.Marshal(storedObjectMeta{
		UpdatedAt: updatedAt,
		Labels:    labels,
	})
	if err != nil {
		return nil, err
	}
	if uint64(len(metaBytes)) > math.MaxUint32 || len(metaBytes) > math.MaxInt-8-len(data) {
		return nil, errors.New("objstore/etcd: object metadata exceeds frame limit")
	}
	buf := make([]byte, 8+len(metaBytes)+len(data))
	copy(buf[0:4], objectFrameMagic[:])
	binary.BigEndian.PutUint32(buf[4:8], uint32(len(metaBytes)))
	copy(buf[8:8+len(metaBytes)], metaBytes)
	copy(buf[8+len(metaBytes):], data)
	return buf, nil
}

func decodeStoredObject(raw []byte) (storedObject, error) {
	meta, tail, err := splitStoredObject(raw)
	if err != nil {
		return storedObject{}, err
	}
	var data []byte
	if len(tail) > 0 {
		data = append([]byte(nil), tail...)
	}
	return storedObject{
		UpdatedAt: meta.UpdatedAt,
		Labels:    meta.Labels,
		Data:      data,
	}, nil
}

func decodeStoredObjectMeta(raw []byte) (storedObjectMeta, error) {
	meta, _, err := splitStoredObject(raw)
	return meta, err
}
func splitStoredObject(raw []byte) (storedObjectMeta, []byte, error) {
	if len(raw) < 8 || !bytes.Equal(raw[:4], objectFrameMagic[:]) {
		return storedObjectMeta{}, nil, errors.New("objstore/etcd: invalid object frame magic")
	}
	metaLen := int(binary.BigEndian.Uint32(raw[4:8]))
	if metaLen < 0 || metaLen > len(raw)-8 {
		return storedObjectMeta{}, nil, errors.New("objstore/etcd: corrupt object frame metadata length")
	}
	var meta storedObjectMeta
	if err := json.Unmarshal(raw[8:8+metaLen], &meta); err != nil {
		return storedObjectMeta{}, nil, err
	}
	return meta, raw[8+metaLen:], nil
}
