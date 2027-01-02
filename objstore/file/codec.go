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
			if uint64(len(o.Data)) > math.MaxUint32 {
				return nil, errors.New("objstore/file: object payload too large")
			}
			payloadBytes += 4 + int64(len(o.Data))
		}
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	if uint64(len(metaJSON)) > math.MaxUint32 {
		return nil, errors.New("objstore/file: mutation metadata too large")
	}
	size := 8 + int64(len(metaJSON)) + payloadBytes
	if size > math.MaxInt {
		return nil, errors.New("objstore/file: mutation exceeds addressable size")
	}
	buf := make([]byte, 0, size)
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
	if metaLen < 0 || metaLen > len(raw)-8 {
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
	var err error
	mut.PutObjects, err = decodeObjectPayloads(raw[8+metaLen:], meta.PutObjects, "mutation")
	if err != nil {
		return memengine.Mutation{}, err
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
			if uint64(len(o.Data)) > math.MaxUint32 {
				return nil, errors.New("objstore/file: snapshot object payload too large")
			}
			payloadBytes += 4 + int64(len(o.Data))
		}
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	if uint64(len(metaJSON)) > math.MaxUint32 {
		return nil, errors.New("objstore/file: snapshot metadata too large")
	}
	size := 8 + int64(len(metaJSON)) + payloadBytes
	if size > math.MaxInt {
		return nil, errors.New("objstore/file: snapshot exceeds addressable size")
	}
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
	if metaLen < 0 || metaLen > len(raw)-8 {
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
	var err error
	snap.Objects, err = decodeObjectPayloads(raw[8+metaLen:], meta.Objects, "snapshot")
	if err != nil {
		return memengine.Snapshot{}, err
	}
	return snap, nil
}

// decodeObjectPayloads validates bounded lengths before slicing and detaches each
// payload from the input buffer. Mutations and snapshots use the same framing.
func decodeObjectPayloads(raw []byte, headers []objectHeader, kind string) ([]objstore.Object, error) {
	var objs []objstore.Object
	if len(headers) > 0 {
		objs = make([]objstore.Object, len(headers))
	}
	for i, hdr := range headers {
		if len(raw) < 4 {
			return nil, fmt.Errorf("truncated binary %s object length", kind)
		}
		n := int(binary.BigEndian.Uint32(raw[:4]))
		raw = raw[4:]
		if n < 0 || n > len(raw) {
			return nil, fmt.Errorf("truncated binary %s object data", kind)
		}
		objs[i] = objstore.Object{Key: hdr.Key, Revision: hdr.Revision, UpdatedAt: hdr.UpdatedAt,
			Data: append([]byte(nil), raw[:n]...), Labels: hdr.Labels, Lease: hdr.Lease}
		raw = raw[n:]
	}
	if len(raw) != 0 {
		return nil, fmt.Errorf("trailing %d bytes in binary %s", len(raw), kind)
	}
	return objs, nil
}
