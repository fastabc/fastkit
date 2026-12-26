package memory

import (
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/internal/memengine"
)

// Store is an in-memory objstore backend supporting transactions, views,
// metadata listing, watches, leadership leases, object leases, and fencing.
type Store struct {
	*memengine.Engine
}

var (
	_ objstore.Store         = (*Store)(nil)
	_ objstore.MetaLister    = (*Store)(nil)
	_ objstore.LeaseStore    = (*Store)(nil)
	_ objstore.ResumeWatcher = (*Store)(nil)
)

// New creates an empty in-memory Store.
func New() *Store {
	return &Store{Engine: memengine.New(memengine.Options{})}
}

// Close stops internal lease timers and closes active watchers. Idempotent.
func (s *Store) Close() error {
	return s.Engine.Close(nil)
}
