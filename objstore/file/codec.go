package file

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/internal/memengine"
)

var (
	mutationMagic = [4]byte{'F', 'K', 'M', '1'}
	snapshotMagic = [4]byte{'F', 'K', 'S', '1'}
)

type objectHeader struct {
	Key       objstore.Key      `json:"Key"`
	Revision  int64             `json:"Revision"`
	UpdatedAt time.Time         `json:"UpdatedAt"`
	Labels    map[string]string `json:"Labels,omitempty"`
	Lease     objstore.LeaseID  `json:"lease,omitempty"`
}

type binaryMutationMeta struct {
	LeaseReservedThrough int64                         `json:"leaseReservedThrough,omitempty"`
	Version              int64                         `json:"v"`
	LogSeq               int64                         `json:"seq,omitempty"`
	PutObjects           []objectHeader                `json:"put,omitempty"`
	DeleteObjects        []objstore.Key                `json:"del,omitempty"`
	PutLease             *objstore.Lease               `json:"pl,omitempty"`
	DeleteLease          string                        `json:"dl,omitempty"`
	PutObjectLease       *memengine.StoredObjectLease  `json:"pol,omitempty"`
	PutObjectLeases      []memengine.StoredObjectLease `json:"pols,omitempty"`
	DeleteObjectLease    objstore.LeaseID              `json:"dol,omitempty"`
}

type binarySnapshotMeta struct {
	LeaseReservedThrough int64                         `json:"leaseReservedThrough,omitempty"`
	Version              int64                         `json:"version"`
	LogSeq               int64                         `json:"logSeq,omitempty"`
	Objects              []objectHeader                `json:"objects,omitempty"`
	Leases               []objstore.Lease              `json:"leases,omitempty"`
	ObjectLeases         []memengine.StoredObjectLease `json:"objectLeases,omitempty"`
}

func encodeMutation(mut memengine.Mutation) ([]byte, error) {
	meta := binaryMutationMeta{
		LeaseReservedThrough: mut.LeaseReservedThrough,
		Version:              mut.Version,
		LogSeq:               mut.LogSeq,
		DeleteObjects:        mut.DeleteObjects,
		PutLease:             mut.PutLease,
		DeleteLease:          mut.DeleteLease,
		PutObjectLease:       mut.PutObjectLease,
		PutObjectLeases:      mut.PutObjectLeases,
		DeleteObjectLease:    mut.DeleteObjectLease,
	}
	var payloadBytes int64
	if len(mut.PutObjects) > 0 {
		meta.PutObjects = make([]objectHeader, len(mut.PutObjects))
		for i, o := range mut.PutObjects {
			meta.PutObjects[i] = objectHeader{
				Key:       o.Key,
				Revision:  o.Revision,
				UpdatedAt: o.UpdatedAt,
				Labels:    o.Labels,
				Lease:     o.Lease,
			}
			if len(o.Data) > math.MaxUint32 {
				return nil, errors.New("objstore/file: object payload too large")
			}
			payloadBytes += 4 + int64(len(o.Data))
		}
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	if len(metaJSON) > math.MaxUint32 {
		return nil, errors.New("objstore/file: mutation metadata too large")
	}
	buf := make([]byte, 0, 8+int64(len(metaJSON))+payloadBytes)
	buf = append(buf, mutationMagic[:]...)
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(metaJSON)))
	buf = append(buf, metaJSON...)
	for _, o := range mut.PutObjects {
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(o.Data)))
		buf = append(buf, o.Data...)
	}
	return buf, nil
}

func decodeMutation(raw []byte) (memengine.Mutation, error) {
	if len(raw) < 8 || !bytes.Equal(raw[:4], mutationMagic[:]) {
		return memengine.Mutation{}, errors.New("invalid binary mutation magic")
	}
	metaLen := int(binary.BigEndian.Uint32(raw[4:8]))
	if 8+metaLen > len(raw) {
		return memengine.Mutation{}, errors.New("truncated binary mutation metadata")
	}
	var meta binaryMutationMeta
	if err := json.Unmarshal(raw[8:8+metaLen], &meta); err != nil {
		return memengine.Mutation{}, err
	}
	if meta.LeaseReservedThrough < 0 {
		return memengine.Mutation{}, errors.New("invalid lease reservation")
	}
	mut := memengine.Mutation{
		LeaseReservedThrough: meta.LeaseReservedThrough,
		Version:              meta.Version,
		LogSeq:               meta.LogSeq,
		DeleteObjects:        meta.DeleteObjects,
		PutLease:             meta.PutLease,
		DeleteLease:          meta.DeleteLease,
		PutObjectLease:       meta.PutObjectLease,
		PutObjectLeases:      meta.PutObjectLeases,
		DeleteObjectLease:    meta.DeleteObjectLease,
	}
	// Single-bind records retain their established WAL field; Apply uses
	// the plural form for multiple bindings in the same atomic frame.
	if meta.PutObjectLease != nil && len(meta.PutObjectLeases) > 0 {
		return memengine.Mutation{}, errors.New("ambiguous object lease mutation metadata")
	}
	leaseIDs := make(map[objstore.LeaseID]struct{}, len(meta.PutObjectLeases))
	for _, lease := range meta.PutObjectLeases {
		if _, duplicate := leaseIDs[lease.ID]; duplicate || lease.ID <= 0 || lease.TTL <= 0 {
			return memengine.Mutation{}, errors.New("invalid object lease mutation metadata")
		}
		leaseIDs[lease.ID] = struct{}{}
	}
	off := 8 + metaLen
	if len(meta.PutObjects) > 0 {
		mut.PutObjects = make([]objstore.Object, len(meta.PutObjects))
		for i, hdr := range meta.PutObjects {
			if off+4 > len(raw) {
				return memengine.Mutation{}, errors.New("truncated binary mutation object length")
			}
			dLen := int(binary.BigEndian.Uint32(raw[off : off+4]))
			off += 4
			if off+dLen > len(raw) {
				return memengine.Mutation{}, errors.New("truncated binary mutation object data")
			}
			var data []byte
			if dLen > 0 {
				data = append([]byte(nil), raw[off:off+dLen]...)
			}
			off += dLen
			mut.PutObjects[i] = objstore.Object{
				Key:       hdr.Key,
				Revision:  hdr.Revision,
				UpdatedAt: hdr.UpdatedAt,
				Data:      data,
				Labels:    hdr.Labels,
				Lease:     hdr.Lease,
			}
		}
	}
	if off != len(raw) {
		return memengine.Mutation{}, fmt.Errorf("trailing %d bytes in binary mutation", len(raw)-off)
	}
	return mut, nil
}

func encodeSnapshot(snap memengine.Snapshot, maxBytes int64) ([]byte, error) {
	meta := binarySnapshotMeta{
		LeaseReservedThrough: snap.LeaseReservedThrough,
		Version:              snap.Version,
		LogSeq:               snap.LogSeq,
		Leases:               snap.Leases,
		ObjectLeases:         snap.ObjectLeases,
	}
	var payloadBytes int64
	if len(snap.Objects) > 0 {
		meta.Objects = make([]objectHeader, len(snap.Objects))
		for i, o := range snap.Objects {
			meta.Objects[i] = objectHeader{
				Key:       o.Key,
				Revision:  o.Revision,
				UpdatedAt: o.UpdatedAt,
				Labels:    o.Labels,
				Lease:     o.Lease,
			}
			if len(o.Data) > math.MaxUint32 {
				return nil, errors.New("objstore/file: snapshot object payload too large")
			}
			payloadBytes += 4 + int64(len(o.Data))
		}
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	if len(metaJSON) > math.MaxUint32 {
		return nil, errors.New("objstore/file: snapshot metadata too large")
	}
	size := 8 + int64(len(metaJSON)) + payloadBytes
	if size > maxBytes {
		return nil, fmt.Errorf("objstore/file: checkpoint size %d exceeds MaxSnapshotBytes %d", size, maxBytes)
	}
	buf := make([]byte, 0, size)
	buf = append(buf, snapshotMagic[:]...)
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(metaJSON)))
	buf = append(buf, metaJSON...)
	for _, o := range snap.Objects {
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(o.Data)))
		buf = append(buf, o.Data...)
	}
	return buf, nil
}

func decodeSnapshot(raw []byte) (memengine.Snapshot, error) {
	if len(raw) < 8 || !bytes.Equal(raw[:4], snapshotMagic[:]) {
		return memengine.Snapshot{}, errors.New("invalid binary snapshot magic")
	}
	metaLen := int(binary.BigEndian.Uint32(raw[4:8]))
	if 8+metaLen > len(raw) {
		return memengine.Snapshot{}, errors.New("truncated binary snapshot metadata")
	}
	var meta binarySnapshotMeta
	if err := json.Unmarshal(raw[8:8+metaLen], &meta); err != nil {
		return memengine.Snapshot{}, err
	}
	if meta.LeaseReservedThrough < 0 {
		return memengine.Snapshot{}, errors.New("invalid lease reservation")
	}
	snap := memengine.Snapshot{
		LeaseReservedThrough: meta.LeaseReservedThrough,
		Version:              meta.Version,
		LogSeq:               meta.LogSeq,
		Leases:               meta.Leases,
		ObjectLeases:         meta.ObjectLeases,
	}
	off := 8 + metaLen
	if len(meta.Objects) > 0 {
		snap.Objects = make([]objstore.Object, len(meta.Objects))
		for i, hdr := range meta.Objects {
			if off+4 > len(raw) {
				return memengine.Snapshot{}, errors.New("truncated binary snapshot object length")
			}
			dLen := int(binary.BigEndian.Uint32(raw[off : off+4]))
			off += 4
			if off+dLen > len(raw) {
				return memengine.Snapshot{}, errors.New("truncated binary snapshot object data")
			}
			var data []byte
			if dLen > 0 {
				data = append([]byte(nil), raw[off:off+dLen]...)
			}
			off += dLen
			snap.Objects[i] = objstore.Object{
				Key:       hdr.Key,
				Revision:  hdr.Revision,
				UpdatedAt: hdr.UpdatedAt,
				Data:      data,
				Labels:    hdr.Labels,
				Lease:     hdr.Lease,
			}
		}
	}
	if off != len(raw) {
		return memengine.Snapshot{}, fmt.Errorf("trailing %d bytes in binary snapshot", len(raw)-off)
	}
	return snap, nil
}
