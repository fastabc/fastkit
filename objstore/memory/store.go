package memory

import (
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/internal/memengine"
)

// Options customizes an in-memory Store.
type Options struct {
	// WatchBuffer sets live capacity in revision batches (default 1024).
	// Replay may expand it to fit retained matches. Slow readers must resync.
	WatchBuffer int
	// WatchHistory sets how many recent revision batches are retained for
	// WatchFrom replay (default 1024).
	WatchHistory int
}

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

// New creates an empty in-memory Store with default options.
func New() *Store {
	return NewWithOptions(Options{})
}

// NewWithOptions creates an empty in-memory Store with custom WatchBuffer and WatchHistory.
func NewWithOptions(opts Options) *Store {
	return &Store{Engine: memengine.New(memengine.Options{
		WatchBuffer:  opts.WatchBuffer,
		WatchHistory: opts.WatchHistory,
	})}
}

// Close stops internal lease timers and closes active watchers. Idempotent.
func (s *Store) Close() error {
	return s.Engine.Close(nil)
}
