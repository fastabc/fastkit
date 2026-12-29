package geo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const defaultReloadInterval = 5 * time.Minute

// ProviderConfig configures a SIGBUS-safe hot-reloading GeoIP Provider.
type ProviderConfig struct {
	Path                string
	Format              Format
	WantedCodes         []string
	MaxFileBytes        int64
	ReloadInterval      time.Duration
	DisableWatch        bool
	AllowMissingInitial bool
	Update              *UpdateConfig
	Logger              *slog.Logger
}

// ProviderStatus reports runtime telemetry for a Provider.
type ProviderStatus struct {
	Loaded     bool
	Path       string
	Metadata   Metadata
	LastReload time.Time
	LastUpdate time.Time
	LastError  string
}

type snapshot struct {
	db    *DB
	stamp fileStamp
}

// Provider manages an immutable DB snapshot stored in an atomic.Pointer so
// concurrent lookups never block and file replacements never trigger SIGBUS.
type Provider struct {
	cfg      ProviderConfig
	openOpts []OpenOption
	updater  *updater
	logger   *slog.Logger

	snap     atomic.Pointer[snapshot]
	reloadMu sync.Mutex

	stateMu    sync.Mutex
	lastReload time.Time
	lastUpdate time.Time
	lastError  string
	closed     bool
}

// NewProvider validates cfg and loads the initial database file when present.
func NewProvider(cfg ProviderConfig) (*Provider, error) {
	cfg.Path = strings.TrimSpace(cfg.Path)
	cfg.Format = normalizeFormat(cfg.Format)
	if !validConfiguredFormat(cfg.Format) {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedFormat, cfg.Format)
	}
	if cfg.MaxFileBytes < 0 {
		return nil, errors.New("geoip: MaxFileBytes must not be negative")
	}
	if cfg.MaxFileBytes == 0 {
		cfg.MaxFileBytes = DefaultMaxBytes
	}
	if cfg.ReloadInterval < 0 {
		return nil, errors.New("geoip: ReloadInterval must not be negative")
	}
	if cfg.Path != "" && !cfg.DisableWatch && cfg.ReloadInterval == 0 {
		cfg.ReloadInterval = defaultReloadInterval
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	var openOpts []OpenOption
	if cfg.Format != FormatAuto {
		openOpts = append(openOpts, WithFormat(cfg.Format))
	}
	if len(cfg.WantedCodes) > 0 {
		openOpts = append(openOpts, WithWantedCodes(cfg.WantedCodes...))
	}
	openOpts = append(openOpts, WithMaxBytes(cfg.MaxFileBytes))

	var upd *updater
	if cfg.Update != nil {
		if cfg.Path == "" {
			return nil, errors.New("geoip: Update requires a non-empty Path")
		}
		var err error
		upd, err = newUpdater(*cfg.Update, cfg.Format, cfg.WantedCodes, cfg.MaxFileBytes)
		if err != nil {
			return nil, err
		}
	}

	p := &Provider{
		cfg:      cfg,
		openOpts: openOpts,
		updater:  upd,
		logger:   logger,
	}

	if cfg.Path != "" {
		stamp, statErr := statFileStamp(cfg.Path)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) && cfg.AllowMissingInitial {
				return p, nil
			}
			return nil, fmt.Errorf("geoip: stat %q: %w", cfg.Path, statErr)
		}
		db, err := OpenFile(cfg.Path, openOpts...)
		if err != nil {
			return nil, fmt.Errorf("geoip: open %q: %w", cfg.Path, err)
		}
		p.snap.Store(&snapshot{db: db, stamp: stamp})
		p.lastReload = time.Now().UTC()
	}
	return p, nil
}

// Snapshot returns the currently active immutable DB, or nil if none is loaded.
func (p *Provider) Snapshot() *DB {
	if p == nil {
		return nil
	}
	if s := p.snap.Load(); s != nil {
		return s.db
	}
	return nil
}

// LookupLocation resolves coarse geolocation metadata from the active snapshot.
func (p *Provider) LookupLocation(addr netip.Addr) Location {
	return p.Snapshot().LookupLocation(addr)
}

// LookupCountry resolves the uppercase ISO country code from the active snapshot.
func (p *Provider) LookupCountry(addr netip.Addr) string {
	return p.Snapshot().LookupCountry(addr)
}

// LookupASN resolves ASN metadata from the active snapshot.
func (p *Provider) LookupASN(addr netip.Addr) ASN {
	return p.Snapshot().LookupASN(addr)
}

// MatchCode reports whether addr belongs to code in the active snapshot.
func (p *Provider) MatchCode(addr netip.Addr, code string) bool {
	return p.Snapshot().MatchCode(addr, code)
}

// Prefixes returns loaded CIDRs for code from the active snapshot.
func (p *Provider) Prefixes(code string) []netip.Prefix {
	return p.Snapshot().Prefixes(code)
}

// Codes returns sorted uppercase tags loaded in the active snapshot.
func (p *Provider) Codes() []string {
	return p.Snapshot().Codes()
}

// Status returns a point-in-time snapshot of Provider metadata and timestamps.
func (p *Provider) Status() ProviderStatus {
	if p == nil {
		return ProviderStatus{}
	}
	st := ProviderStatus{Path: p.cfg.Path}
	if s := p.snap.Load(); s != nil && s.db != nil {
		st.Loaded = true
		st.Metadata = s.db.Metadata()
	}
	p.stateMu.Lock()
	st.LastReload = p.lastReload
	st.LastUpdate = p.lastUpdate
	st.LastError = p.lastError
	p.stateMu.Unlock()
	return st
}

// Reload checks whether cfg.Path changed on disk and atomically swaps the
// active snapshot. Errors leave the last-known-good snapshot untouched.
func (p *Provider) Reload(ctx context.Context) (bool, error) {
	if p == nil || p.cfg.Path == "" {
		return false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	p.reloadMu.Lock()
	defer p.reloadMu.Unlock()

	stamp, err := statFileStamp(p.cfg.Path)
	if err != nil {
		p.recordError(err)
		return false, fmt.Errorf("geoip: stat %q: %w", p.cfg.Path, err)
	}
	if cur := p.snap.Load(); cur != nil && cur.stamp == stamp {
		return false, nil
	}
	db, err := OpenFile(p.cfg.Path, p.openOpts...)
	if err != nil {
		p.recordError(err)
		return false, fmt.Errorf("geoip: reload %q: %w", p.cfg.Path, err)
	}
	p.snap.Store(&snapshot{db: db, stamp: stamp})
	p.recordReloadSuccess()
	return true, nil
}

// UpdateNow executes a remote database update (Mode B), validates and writes
// the artifact atomically, and swaps the active snapshot immediately.
func (p *Provider) UpdateNow(ctx context.Context) (UpdateResult, error) {
	if p == nil || p.updater == nil {
		return UpdateResult{}, errors.New("geoip: auto-update is not configured")
	}
	p.reloadMu.Lock()
	defer p.reloadMu.Unlock()

	res, db, err := p.updater.fetchAndCommit(ctx, p.cfg.Path)
	if err != nil {
		p.recordError(err)
		return res, err
	}
	if res.NotModified {
		p.recordUpdateSuccess()
		return res, nil
	}
	stamp, _ := statFileStamp(p.cfg.Path)
	p.snap.Store(&snapshot{db: db, stamp: stamp})
	p.recordUpdateSuccess()
	return res, nil
}

// Run executes Mode A file watching and/or Mode B scheduled updates until ctx
// is canceled. Errors during background refreshes are logged while preserving
// the last-known-good snapshot.
func (p *Provider) Run(ctx context.Context) error {
	if p == nil {
		return nil
	}
	if p.updater != nil && p.snap.Load() == nil {
		if res, err := p.UpdateNow(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			p.logger.Warn("geoip: initial download failed", "path", p.cfg.Path, "error", err)
		} else if !res.NotModified {
			meta := p.Status().Metadata
			p.logger.Info("geoip: initial database downloaded", "path", p.cfg.Path, "format", meta.Format, "database_type", meta.DatabaseType, "url", res.UsedURL, "bytes", res.SizeBytes)
		}
	}

	var reloadTick <-chan time.Time
	var reloadTicker *time.Ticker
	if p.cfg.Path != "" && !p.cfg.DisableWatch && p.cfg.ReloadInterval > 0 {
		reloadTicker = time.NewTicker(p.cfg.ReloadInterval)
		defer reloadTicker.Stop()
		reloadTick = reloadTicker.C
	}

	var updateTick <-chan time.Time
	var updateTicker *time.Ticker
	if p.updater != nil && p.updater.cfg.Interval > 0 {
		updateTicker = time.NewTicker(p.updater.cfg.Interval)
		defer updateTicker.Stop()
		updateTick = updateTicker.C
	}

	if reloadTick == nil && updateTick == nil {
		<-ctx.Done()
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-reloadTick:
			reloaded, err := p.Reload(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				p.logger.Warn("geoip: hot reload failed; keeping previous snapshot", "path", p.cfg.Path, "error", err)
				continue
			}
			if reloaded {
				meta := p.Status().Metadata
				p.logger.Info("geoip: database reloaded", "path", p.cfg.Path, "format", meta.Format, "bytes", meta.ByteSize)
			}
		case <-updateTick:
			res, err := p.UpdateNow(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				p.logger.Warn("geoip: scheduled update failed; keeping previous snapshot", "path", p.cfg.Path, "error", err)
				continue
			}
			if !res.NotModified {
				meta := p.Status().Metadata
				p.logger.Info("geoip: database updated", "path", p.cfg.Path, "format", meta.Format, "database_type", meta.DatabaseType, "url", res.UsedURL, "bytes", res.SizeBytes)
			}
		}
	}
}

// Close marks the provider closed and releases idle HTTP resources.
func (p *Provider) Close() error {
	if p == nil {
		return nil
	}
	p.stateMu.Lock()
	if p.closed {
		p.stateMu.Unlock()
		return nil
	}
	p.closed = true
	p.stateMu.Unlock()
	if p.updater != nil && p.updater.client != nil {
		p.updater.client.CloseIdleConnections()
	}
	return nil
}

func (p *Provider) recordReloadSuccess() {
	p.stateMu.Lock()
	p.lastReload = time.Now().UTC()
	p.lastError = ""
	p.stateMu.Unlock()
}

func (p *Provider) recordUpdateSuccess() {
	now := time.Now().UTC()
	p.stateMu.Lock()
	p.lastUpdate = now
	p.lastReload = now
	p.lastError = ""
	p.stateMu.Unlock()
}

func (p *Provider) recordError(err error) {
	if err == nil {
		return
	}
	p.stateMu.Lock()
	p.lastError = err.Error()
	p.stateMu.Unlock()
}
