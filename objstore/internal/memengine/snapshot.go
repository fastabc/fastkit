package memengine

import (
	"slices"
	"sort"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

// StoredObjectLease is the JSON-persisted metadata for an object lease.
type StoredObjectLease struct {
	ID  objstore.LeaseID `json:"id"`
	TTL time.Duration    `json:"ttl"`
}

// Snapshot is the full serialized state handed to Persist on checkpoint/compaction.
type Snapshot struct {
	LeaseReservedThrough int64               `json:"leaseReservedThrough,omitempty"`
	Version              int64               `json:"version"`
	LogSeq               int64               `json:"logSeq,omitempty"`
	Objects              []objstore.Object   `json:"objects,omitempty"`
	Leases               []objstore.Lease    `json:"leases,omitempty"`
	ObjectLeases         []StoredObjectLease `json:"objectLeases,omitempty"`
}

// Mutation captures one atomic state delta for O(mutation) WAL persistence.
type Mutation struct {
	LeaseReservedThrough int64               `json:"leaseReservedThrough,omitempty"`
	Version              int64               `json:"v"`
	LogSeq               int64               `json:"seq,omitempty"`
	PutObjects           []objstore.Object   `json:"put,omitempty"`
	DeleteObjects        []objstore.Key      `json:"del,omitempty"`
	PutLease             *objstore.Lease     `json:"pl,omitempty"`
	DeleteLease          string              `json:"dl,omitempty"`
	PutObjectLease       *StoredObjectLease  `json:"pol,omitempty"`
	PutObjectLeases      []StoredObjectLease `json:"pols,omitempty"`
	DeleteObjectLease    objstore.LeaseID    `json:"dol,omitempty"`
}

// Replayer incrementally folds WAL mutations onto a base Snapshot in O(live keys)
// memory without buffering the full mutation history slice.
type Replayer struct {
	leaseReservedThrough int64
	baseVersion          int64
	baseLogSeq           int64
	ver                  int64
	logSeq               int64
	objs                 map[objstore.Key]objstore.Object
	leases               map[string]objstore.Lease
	objLeases            map[objstore.LeaseID]time.Duration
	applied              int
}

// NewReplayer initializes a streaming mutation folder from base.
func NewReplayer(base Snapshot) *Replayer {
	r := &Replayer{
		leaseReservedThrough: base.LeaseReservedThrough,
		baseVersion:          base.Version,
		baseLogSeq:           base.LogSeq,
		ver:                  base.Version,
		logSeq:               base.LogSeq,
		objs:                 make(map[objstore.Key]objstore.Object, len(base.Objects)),
		leases:               make(map[string]objstore.Lease, len(base.Leases)),
		objLeases:            make(map[objstore.LeaseID]time.Duration, len(base.ObjectLeases)),
	}
	for _, o := range base.Objects {
		o.Key = o.Key.Normalized()
		r.objs[o.Key] = o
	}
	for _, l := range base.Leases {
		r.leases[l.Name] = l
	}
	for _, ol := range base.ObjectLeases {
		r.objLeases[ol.ID] = ol.TTL
	}
	return r
}

// Apply folds one committed WAL mutation onto the replayer state. It returns
// true when the mutation was newer than the base snapshot and applied.
func (r *Replayer) Apply(m Mutation) bool {
	if m.LogSeq > 0 && m.LogSeq <= r.baseLogSeq {
		return false
	}
	if m.LogSeq == 0 && m.Version <= r.baseVersion {
		return false
	}
	r.leaseReservedThrough = max(r.leaseReservedThrough, m.LeaseReservedThrough)
	if m.LogSeq > r.logSeq {
		r.logSeq = m.LogSeq
	}
	if m.Version > r.ver {
		r.ver = m.Version
	}
	for _, o := range m.PutObjects {
		o.Key = o.Key.Normalized()
		r.objs[o.Key] = o
	}
	for _, k := range m.DeleteObjects {
		delete(r.objs, k.Normalized())
	}
	if m.PutLease != nil {
		r.leases[m.PutLease.Name] = *m.PutLease
	}
	if m.DeleteLease != "" {
		delete(r.leases, m.DeleteLease)
	}
	if m.PutObjectLease != nil {
		r.objLeases[m.PutObjectLease.ID] = m.PutObjectLease.TTL
	}
	for _, lease := range m.PutObjectLeases {
		r.objLeases[lease.ID] = lease.TTL
	}
	if m.DeleteObjectLease != 0 {
		delete(r.objLeases, m.DeleteObjectLease)
	}
	r.applied++
	return true
}

// Applied returns how many WAL mutations were newer than base and applied.
func (r *Replayer) Applied() int { return r.applied }

// Build materializes the deterministically sorted Snapshot.
func (r *Replayer) Build() Snapshot {
	out := Snapshot{Version: r.ver, LogSeq: r.logSeq, LeaseReservedThrough: r.leaseReservedThrough}
	if len(r.objs) > 0 {
		out.Objects = make([]objstore.Object, 0, len(r.objs))
		for _, o := range r.objs {
			out.Objects = append(out.Objects, o)
		}
		objstore.SortObjects(out.Objects)
	}
	if len(r.leases) > 0 {
		out.Leases = make([]objstore.Lease, 0, len(r.leases))
		for _, l := range r.leases {
			out.Leases = append(out.Leases, l)
		}
		sort.Slice(out.Leases, func(i, j int) bool { return out.Leases[i].Name < out.Leases[j].Name })
	}
	if len(r.objLeases) > 0 {
		out.ObjectLeases = make([]StoredObjectLease, 0, len(r.objLeases))
		for id, ttl := range r.objLeases {
			out.ObjectLeases = append(out.ObjectLeases, StoredObjectLease{ID: id, TTL: ttl})
		}
		slices.SortFunc(out.ObjectLeases, func(a, b StoredObjectLease) int {
			if a.ID < b.ID {
				return -1
			}
			if a.ID > b.ID {
				return 1
			}
			return 0
		})
	}
	return out
}
