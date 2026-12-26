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
	if len(metaBytes) > math.MaxUint32 {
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
	if len(raw) >= 4 && bytes.Equal(raw[:4], objectFrameMagic[:]) {
		if len(raw) < 8 {
			return storedObject{}, errors.New("objstore/etcd: corrupt object frame header")
		}
		metaLen := int(binary.BigEndian.Uint32(raw[4:8]))
		if 8+metaLen > len(raw) {
			return storedObject{}, errors.New("objstore/etcd: corrupt object frame metadata length")
		}
		var meta storedObjectMeta
		if err := json.Unmarshal(raw[8:8+metaLen], &meta); err != nil {
			return storedObject{}, err
		}
		var data []byte
		if tail := raw[8+metaLen:]; len(tail) > 0 {
			data = append([]byte(nil), tail...)
		}
		return storedObject{
			UpdatedAt: meta.UpdatedAt,
			Labels:    meta.Labels,
			Data:      data,
		}, nil
	}
	// Legacy JSON v1 read fallback.
	var stored storedObject
	if err := json.Unmarshal(raw, &stored); err != nil {
		return storedObject{}, err
	}
	return stored, nil
}

func decodeStoredObjectMeta(raw []byte) (storedObjectMeta, error) {
	if len(raw) >= 4 && bytes.Equal(raw[:4], objectFrameMagic[:]) {
		if len(raw) < 8 {
			return storedObjectMeta{}, errors.New("objstore/etcd: corrupt object frame header")
		}
		metaLen := int(binary.BigEndian.Uint32(raw[4:8]))
		if 8+metaLen > len(raw) {
			return storedObjectMeta{}, errors.New("objstore/etcd: corrupt object frame metadata length")
		}
		var meta storedObjectMeta
		if err := json.Unmarshal(raw[8:8+metaLen], &meta); err != nil {
			return storedObjectMeta{}, err
		}
		return meta, nil
	}
	// Legacy JSON v1 read fallback.
	var meta storedObjectMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return storedObjectMeta{}, err
	}
	return meta, nil
}
