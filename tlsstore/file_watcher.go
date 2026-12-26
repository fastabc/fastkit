package tlsstore

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/fastabc/fastkit/fsx"
)

type pairDigest struct {
	cert, key [sha256.Size]byte
}

// Hash only bounded, freshly read contents (never file sizes or mtimes).
func digestPair(cert, key []byte) pairDigest {
	return pairDigest{sha256.Sum256(cert), sha256.Sum256(key)}
}

// FileWatcherOptions configures periodic PEM file hot-reloading into a Slot.
type FileWatcherOptions struct {
	CertPath string
	KeyPath  string
	Interval time.Duration // zero uses DefaultServingFileReloadInterval
	Roots    *fsx.Roots
	SlotOpts SlotOptions
	// Callbacks run synchronously on the polling goroutine. They must not
	// block shutdown or call Stop or TakeManagedSlot on the same watcher.
	OnReload func(cert *tls.Certificate)
	OnError  func(err error)
}

// FileWatcher monitors a (cert, key) PEM file pair and atomically updates a Slot.
type FileWatcher struct {
	opts FileWatcherOptions
	slot *Slot

	mu     sync.Mutex
	run    *watchRun
	taken  bool
	digest pairDigest // belongs to the single polling generation
}

type watchRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// NewFileWatcher eagerly loads and validates the initial certificate pair.
func NewFileWatcher(opts FileWatcherOptions) (*FileWatcher, error) {
	if opts.Interval < 0 {
		return nil, errors.New("tlsstore: invalid file watcher poll interval")
	}
	if opts.Roots != nil {
		roots := *opts.Roots // Freeze which immutable allowlist governs future polls.
		opts.Roots = &roots
	}
	if opts.Interval == 0 {
		opts.Interval = DefaultServingFileReloadInterval
	}
	certPEM, key, err := readWatchedPair(opts)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	cert, err := ParseKeyPairStrict(certPEM, key)
	if err != nil {
		return nil, err
	}
	slot, err := NewSlot(&cert, opts.SlotOpts)
	if err != nil {
		return nil, err
	}
	return &FileWatcher{
		opts:   opts,
		slot:   slot,
		digest: digestPair(certPEM, key),
	}, nil
}

// Slot returns the managed atomic Slot.
func (w *FileWatcher) Slot() *Slot {
	return w.slot
}

// Start begins periodic polling. A Start while the current generation is
// running or stopping is ignored. After its exit a new Start is allowed,
// unless TakeManagedSlot has permanently transferred ownership.
func (w *FileWatcher) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.taken || w.run != nil || ctx.Err() != nil {
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	run := &watchRun{cancel: cancel, done: make(chan struct{})}
	w.run = run
	go func() {
		defer func() {
			cancel()
			w.mu.Lock()
			w.run = nil
			close(run.done)
			w.mu.Unlock()
		}()
		t := time.NewTicker(w.opts.Interval)
		defer t.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-t.C:
				if loopCtx.Err() != nil {
					return
				}
				w.reloadIfChanged()
			}
		}
	}()
}

// Stop waits for this polling generation (including callbacks), not any future
// generation. The last successfully installed certificate stays in the slot.
func (w *FileWatcher) Stop() { w.stop(false) }

// TakeManagedSlot permanently halts local file polling and hands ownership of the
// Slot to an external distributor (allowing SwapVerified + rollback without races).
func (w *FileWatcher) TakeManagedSlot() *Slot {
	w.stop(true)
	return w.slot
}

func (w *FileWatcher) stop(take bool) {
	w.mu.Lock()
	if take {
		w.taken = true
	}
	run := w.run
	w.mu.Unlock()
	if run != nil {
		run.cancel()
		<-run.done
	}
}

func (w *FileWatcher) reloadIfChanged() {
	if err := w.reload(); err != nil && w.opts.OnError != nil {
		w.opts.OnError(err)
	}
}

func (w *FileWatcher) reload() error {
	certPEM, key, err := readWatchedPair(w.opts)
	if err != nil {
		return err
	}
	defer clear(key)
	digest := digestPair(certPEM, key)
	if digest == w.digest {
		return nil
	}
	cert, err := ParseKeyPairStrict(certPEM, key)
	if err != nil {
		return err
	}
	if _, err := w.slot.SwapVerified(&cert); err != nil {
		return err
	}
	w.digest = digest
	if w.opts.OnReload != nil {
		w.opts.OnReload(&cert)
	}
	return nil
}

// The manual watcher supports separate directories and optional operator-supplied
// roots. The strict ServingFileSource has a different, single-generation path
// and permission contract; share only the content comparison.
func readWatchedPair(o FileWatcherOptions) ([]byte, []byte, error) {
	read := func(path string, limit int64) ([]byte, error) {
		if o.Roots != nil {
			return o.Roots.ReadFile(path, limit)
		}
		return fsx.ReadFileWithin(filepath.Dir(path), filepath.Base(path), limit)
	}
	cert, err := read(o.CertPath, MaxCertificatePEMBytes)
	if err != nil {
		return nil, nil, err
	}
	key, err := read(o.KeyPath, MaxPrivateKeyPEMBytes)
	if err != nil {
		return nil, nil, err
	}
	return cert, key, nil
}
