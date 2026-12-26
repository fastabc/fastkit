package tlsstore

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fastabc/fastkit/fsx"
)

// DefaultServingFileReloadInterval bounds background file polling by default.
// Hosts can choose a shorter or longer interval explicitly.
const DefaultServingFileReloadInterval = 10 * time.Minute

var errOpenServingGeneration = errors.New("tlsstore: cannot open serving generation within root")

// ServingFileOptions binds explicit DNS/IP names (or any SNI when
// AllowAnyServerName is set) to a single read-only pair.
// Provide ServerName for one name, ServerNames for a SAN group, or
// AllowAnyServerName for trust-only verification without a fixed SNI (mutually
// exclusive). An IP literal must be the sole configured name, since IP-literal
// clients omit SNI. A candidate must validate before its atomic adoption.
// CertPath and KeyPath must be absolute, distinct regular files in one directory.
// For a versioned publisher switching current -> versions/<id>, specify its stable
// trusted parent as RootDir; all links below it must remain inside the root.
// Use atomic replacement where supported; failed concurrent resolutions or
// publication gaps keep the last-good verified pair until it expires.
// The root and publisher directories must be controlled by a trusted operator.
// Owner optionally enforces Unix UID ownership on the certificate/key files
// (and current-user-or-root ownership on RootDir and generation directories).
// TrustRoots nil uses the system pool; a provided pool replaces it and is cloned.
// OnError reports a changed reload failure, not every poll; a successful poll
// resets the alert. It runs on the polling goroutine and must not block or call Stop.
type ServingFileOptions struct {
	CertPath, KeyPath, RootDir, ServerName string
	ServerNames                            []string
	AllowAnyServerName                     bool
	TrustRoots                             *x509.CertPool
	Owner                                  fsx.OwnerPolicy
	Interval                               time.Duration
	DisableReload                          bool // keep the initially verified pair; do not poll
	OnError                                func(error)
}

type servingWindow struct{ begin, end time.Time }

func (w servingWindow) valid(now time.Time) bool {
	return !now.Before(w.begin) && now.Before(w.end)
}

type servingSnapshot struct {
	pair      *tls.Certificate
	windows   map[string]servingWindow
	allowAny  bool
	anyWindow servingWindow
	digest    pairDigest
}

func (s *servingSnapshot) valid(now time.Time) bool {
	if s == nil {
		return false
	}
	if s.allowAny {
		return s.anyWindow.valid(now)
	}
	if len(s.windows) == 0 {
		return false
	}
	for _, window := range s.windows {
		if !window.valid(now) {
			return false
		}
	}
	return true
}

func (s *servingSnapshot) validFor(host string, now time.Time) bool {
	if s == nil {
		return false
	}
	if s.allowAny {
		return s.anyWindow.valid(now)
	}
	window, ok := s.windows[host]
	return ok && window.valid(now)
}

// ServingFileSource supplies strictly verified in-memory certificates. File I/O
// happens only during construction or polling; failed rotations keep the
// last-good generation until the verified path expires.
type ServingFileSource struct {
	opts                      ServingFileOptions
	roots                     fsx.Roots
	relDir, certName, keyName string
	names                     []string
	nameSet                   map[string]struct{}
	ipName                    string
	now                       func() time.Time
	snapshot                  atomic.Pointer[servingSnapshot]
	mu                        sync.Mutex
	cancel                    context.CancelFunc
	done                      chan struct{}
	stopped                   bool
}

func servingDirOwner(owner fsx.OwnerPolicy) fsx.OwnerPolicy {
	if owner == fsx.OwnerAny {
		return fsx.OwnerAny
	}
	return fsx.OwnerCurrentUserOrRoot
}

// NewServingFileSource validates the initial pair synchronously and fails closed.
// It does not create files or start goroutines. Prefer OpenServingFileSource
// for a running TLS host; New remains useful for offline validation.
func NewServingFileSource(o ServingFileOptions) (*ServingFileSource, error) {
	if o.Owner > fsx.OwnerCurrentUserOrRoot {
		return nil, errors.New("tlsstore: invalid serving owner policy")
	}
	rawNames := o.ServerNames
	if o.AllowAnyServerName {
		if o.ServerName != "" || len(rawNames) != 0 {
			return nil, errors.New("tlsstore: AllowAnyServerName cannot be combined with ServerName or ServerNames")
		}
	} else {
		if o.ServerName != "" {
			if len(rawNames) != 0 {
				return nil, errors.New("tlsstore: configure ServerName or ServerNames, not both")
			}
			rawNames = []string{o.ServerName}
		}
		if len(rawNames) == 0 {
			return nil, errors.New("tlsstore: missing serving origin hostname")
		}
	}
	names := make([]string, 0, len(rawNames))
	nameSet := make(map[string]struct{}, len(rawNames))
	ipName := ""
	for _, raw := range rawNames {
		host, ok := normalizeServingName(raw)
		if !ok {
			return nil, errors.New("tlsstore: invalid serving origin hostname")
		}
		if _, exists := nameSet[host]; exists {
			return nil, errors.New("tlsstore: duplicate serving origin hostname")
		}
		nameSet[host] = struct{}{}
		names = append(names, host)
		if _, err := netip.ParseAddr(host); err == nil {
			if len(rawNames) != 1 {
				return nil, errors.New("tlsstore: IP literal requires a single serving name")
			}
			ipName = host
		}
	}
	// Retain our own normalized list only; do not borrow caller-owned slices.
	o.ServerNames = nil
	validPath := func(p string) bool { return filepath.IsAbs(p) && p == filepath.Clean(p) }
	dir := filepath.Dir(o.CertPath)
	if !validPath(o.CertPath) || !validPath(o.KeyPath) || dir != filepath.Dir(o.KeyPath) || o.CertPath == o.KeyPath {
		return nil, errors.New("tlsstore: serving pair requires distinct absolute files in one directory")
	}
	if o.RootDir == "" {
		o.RootDir = dir
	}
	if !validPath(o.RootDir) || o.RootDir == filepath.Dir(o.RootDir) {
		return nil, errors.New("tlsstore: invalid serving root")
	}
	dirOwner := servingDirOwner(o.Owner)
	info, err := os.Lstat(o.RootDir)
	if err != nil || !info.IsDir() || !fsx.PermissionsAllow(info.Mode(), fsx.OperatorManaged) || fsx.CheckOwner(info, dirOwner) != nil {
		return nil, errors.New("tlsstore: serving root must be a trusted, non-symlink directory")
	}
	rel, err := filepath.Rel(o.RootDir, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, errors.New("tlsstore: pair must be inside serving root")
	}
	roots, err := fsx.NewRoots([]string{o.RootDir})
	if err != nil {
		return nil, errors.New("tlsstore: cannot open serving root")
	}
	if o.TrustRoots != nil {
		o.TrustRoots = o.TrustRoots.Clone()
	}
	if o.Interval == 0 {
		o.Interval = DefaultServingFileReloadInterval
	}
	if o.Interval < 0 {
		return nil, errors.New("tlsstore: invalid serving poll interval")
	}
	s := &ServingFileSource{opts: o, roots: roots, relDir: rel, certName: filepath.Base(o.CertPath), keyName: filepath.Base(o.KeyPath), names: names, nameSet: nameSet, ipName: ipName, now: time.Now}
	if err := s.reload(); err != nil {
		return nil, err
	}
	return s, nil
}

// OpenServingFileSource validates the initial certificate pair and starts
// polling file contents by default (10min unless Interval is set). Set
// DisableReload to keep only the initial verified pair. The host owns Stop
// and calls it after draining TLS traffic. Canceling ctx stops polling;
// Stop also clears the active certificate.
func OpenServingFileSource(ctx context.Context, o ServingFileOptions) (*ServingFileSource, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s, err := NewServingFileSource(o)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		s.Stop()
		return nil, err
	}
	s.Start(ctx)
	return s, nil
}

// Start enables periodic reload. Starting twice is harmless; Stop is terminal.
func (s *ServingFileSource) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.cancel != nil || s.opts.DisableReload || ctx.Err() != nil {
		return
	}
	ctx, s.cancel = context.WithCancel(ctx)
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		tick := time.NewTicker(s.opts.Interval)
		defer tick.Stop()
		var lastError string
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if ctx.Err() != nil {
					return
				}
				err := s.reload()
				if err == nil {
					lastError = ""
				} else if message := err.Error(); message != lastError {
					lastError = message
					if s.opts.OnError != nil {
						s.opts.OnError(err)
					}
				}
			}
		}
	}()
}

// Stop waits for polling and clears the active pair, even if Start was never called.
func (s *ServingFileSource) Stop() {
	s.mu.Lock()
	s.stopped = true
	done := s.done
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	if done != nil {
		<-done
	}
	s.snapshot.Store(nil)
}

// Ready reports whether every configured name has a valid verified path now.
func (s *ServingFileSource) Ready() bool { return s.snapshot.Load().valid(s.now()) }

// ReadyFor checks the verified serving path for one explicitly configured name.
func (s *ServingFileSource) ReadyFor(host string) bool {
	host, ok := normalizeServingName(host)
	return ok && s.snapshot.Load().validFor(host, s.now())
}

func normalizeServingName(raw string) (string, bool) {
	if mayBeIPLiteral(raw) {
		if ip, err := netip.ParseAddr(raw); err == nil {
			if ip.Zone() != "" {
				return "", false
			}
			return ip.String(), true
		}
	}
	if !validDNSLabels(raw) {
		return "", false
	}
	return strings.ToLower(raw), true
}

// GetCertificate reads the active snapshot only. Exact SNI is required unless
// AllowAnyServerName is enabled or the source is configured for a single IP literal.
func (s *ServingFileSource) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if hello == nil {
		return nil, errors.New("tlsstore: unrecognized TLS server name")
	}
	if s.opts.AllowAnyServerName {
		snap := s.snapshot.Load()
		if !snap.valid(s.now()) {
			return nil, errors.New("tlsstore: no currently valid serving certificate")
		}
		return snap.pair, nil
	}
	host := hello.ServerName
	if host == "" {
		host = s.ipName
	}
	host, ok := normalizeServingName(host)
	if _, allowed := s.nameSet[host]; !ok || !allowed {
		return nil, errors.New("tlsstore: unrecognized TLS server name")
	}
	snap := s.snapshot.Load()
	if !snap.validFor(host, s.now()) {
		return nil, errors.New("tlsstore: no currently valid serving certificate")
	}
	return snap.pair, nil
}

func (s *ServingFileSource) reload() error {
	dirOwner := servingDirOwner(s.opts.Owner)
	base, err := s.roots.OpenRoot(s.opts.RootDir)
	if err != nil {
		return errors.New("tlsstore: unavailable serving root")
	}
	defer func() { _ = base.Close() }()
	if info, err := base.Stat("."); err != nil || !fsx.PermissionsAllow(info.Mode(), fsx.OperatorManaged) || fsx.CheckOwner(info, dirOwner) != nil {
		return errors.New("tlsstore: unsafe serving root permissions")
	}
	// OpenRoot confines relative links to base and pins the generation directory
	// descriptor. A concurrent current rename cannot mix certificate and key.
	// The final dot forces a directory traversal before the last open.
	// Go 1.25 on Unix otherwise opens the last component before checking
	// that it is a directory, which can block polling and shutdown.
	genPath := s.relDir + string(filepath.Separator) + "."
	var gen *os.Root
	// Link resolution is itself a sequence of filesystem operations. Even
	// an atomic publication can temporarily make it fail. Retry a fixed
	// number of times without relaxing the root boundary.
	for range 3 {
		gen, err = base.OpenRoot(genPath)
		if err == nil {
			break
		}
	}
	if err != nil {
		return errOpenServingGeneration
	}
	defer func() { _ = gen.Close() }()
	if info, err := gen.Stat("."); err != nil || !fsx.PermissionsAllow(info.Mode(), fsx.OperatorManaged) || fsx.CheckOwner(info, dirOwner) != nil {
		return errors.New("tlsstore: unsafe serving generation permissions")
	}
	cert, err := readServingPEM(gen, s.certName, false, s.opts.Owner)
	if err != nil {
		return err
	}
	key, err := readServingPEM(gen, s.keyName, true, s.opts.Owner)
	if err != nil {
		return err
	}
	defer clear(key)
	digest := digestPair(cert, key)
	now := s.now()
	old := s.snapshot.Load()
	if old.valid(now) && old.digest == digest {
		return nil
	}
	pair, err := ParseKeyPairStrict(cert, key)
	if err != nil {
		return errors.New("tlsstore: invalid serving certificate/key pair")
	}
	if s.opts.AllowAnyServerName {
		vp, err := VerifyPair(&pair, VerifyPolicy{
			AllowAnyServerName:    true,
			TrustRoots:            s.opts.TrustRoots,
			Now:                   now,
			RequirePresentedChain: true,
		})
		if err != nil {
			return err
		}
		s.snapshot.Store(&servingSnapshot{
			pair:      &pair,
			allowAny:  true,
			anyWindow: servingWindow{vp.NotBefore, vp.NotAfter},
			digest:    digest,
		})
		return nil
	}
	windows := make(map[string]servingWindow, len(s.names))
	for _, name := range s.names {
		begin, end, err := VerifyServerCertificate(&pair, name, s.opts.TrustRoots, now)
		if err != nil {
			return err
		}
		windows[name] = servingWindow{begin, end}
	}
	s.snapshot.Store(&servingSnapshot{pair: &pair, windows: windows, digest: digest})
	return nil
}

func readServingPEM(dir *os.Root, name string, key bool, owner fsx.OwnerPolicy) ([]byte, error) {
	policy := fsx.ReadPolicy{
		MaxBytes:        MaxCertificatePEMBytes,
		Permissions:     fsx.OperatorManaged,
		Owner:           owner,
		RequireNonEmpty: true,
	}
	if key {
		policy.MaxBytes = MaxPrivateKeyPEMBytes
		policy.Permissions = fsx.GroupReadable
	}
	raw, err := fsx.ReadRegularAt(dir, name, policy)
	if err != nil {
		return nil, errors.New("tlsstore: unsafe or invalid serving PEM")
	}
	return raw, nil
}
