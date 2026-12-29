package bbolt

import (
	"time"

	"github.com/fastabc/fastkit/objstore"
	bolt "go.etcd.io/bbolt"
)

// A known hint is either empty or no later than the first expiry. A renewal
// or revocation can leave it early. Only a full scan may move it later.
type expiryHint struct {
	known bool
	at    time.Time
}

func (h expiryHint) due(now time.Time) bool {
	return !h.known || (!h.at.IsZero() && !now.Before(h.at))
}

func (h *expiryHint) includeStored(at time.Time) {
	// Compare exactly the timestamp represented by the on-disk nanoseconds.
	at = time.Unix(0, at.UnixNano()).UTC()
	if h.known && (h.at.IsZero() || at.Before(h.at)) {
		h.at = at
	}
}

func (p *publication) scanExpired(tx *bolt.Tx, decode func([]byte) (time.Duration, time.Time, error)) ([]objstore.LeaseID, error) {
	if !p.expiry.due(p.now) {
		return nil, nil
	}
	hint := expiryHint{known: true}
	var expired []objstore.LeaseID
	c := tx.Bucket(bucketObjLeases).Cursor()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		_, exp, err := decode(v)
		if err != nil {
			return nil, err
		}
		if exp.After(p.now) {
			hint.includeStored(exp)
			continue
		}
		id, err := decodeInt64BE(k)
		if err != nil {
			return nil, err
		}
		expired = append(expired, objstore.LeaseID(id))
	}
	p.expiry = hint
	return expired, nil
}

func (p *publication) sweep(tx *bolt.Tx) error {
	expired, err := p.scanExpired(tx, decodeObjLease)
	if err != nil || len(expired) == 0 {
		return err
	}
	return p.deleteExpired(tx, expired)
}

func (p *publication) deleteExpired(tx *bolt.Tx, expired []objstore.LeaseID) error {
	var allEvents []objstore.Event
	for _, id := range expired {
		ev, err := deleteLeaseAndObjectsTx(tx, id)
		if err != nil {
			return err
		}
		allEvents = append(allEvents, ev...)
	}
	if len(allEvents) == 0 {
		return nil
	}
	nextRev, err := bumpRevisionTx(tx)
	if err != nil {
		return err
	}
	for i := range allEvents {
		allEvents[i].Object.Revision = nextRev
	}
	p.batches = append(p.batches, objstore.RevisionBatch{Revision: nextRev, Events: allEvents})
	return nil
}
