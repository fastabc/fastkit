package tlsstore

import (
	"crypto/tls"
	"errors"
	"net/netip"
	"strings"
	"sync/atomic"

	"github.com/fastabc/fastkit/domainmatch"
)

// ErrNoCertificate is returned when neither a matching certificate, a fallback,
// nor a default certificate is available.
var ErrNoCertificate = errors.New("tlsstore: no matching certificate")

// Entry associates one certificate Slot with DNS names (exact or *.wildcard) and IP literals.
type Entry struct {
	DNSNames []string
	IPs      []string
	Slot     *Slot
}

type snapshot struct {
	exact       map[string]*Slot
	wildcard    map[string]*Slot
	ipExact     map[netip.Addr]*Slot
	defaultSlot *Slot
}

// Store serves TLS certificates on the handshake hot path with zero locks and
// zero heap allocations for normalized lowercase exact/wildcard SNI lookups.
type Store struct {
	snap     atomic.Pointer[snapshot]
	fallback atomic.Pointer[func(*tls.ClientHelloInfo) (*tls.Certificate, error)]
}

// NewStore creates an empty lock-free SNI Store.
func NewStore() *Store {
	s := &Store{}
	s.snap.Store(&snapshot{})
	return s
}

// SetFallback configures a callback invoked when no entry matches the handshake SNI.
// Return (nil, nil) or ErrNoCertificate to try the default slot. Any other
// error is returned to the caller; an unavailable provider is not a miss.
func (s *Store) SetFallback(fn func(*tls.ClientHelloInfo) (*tls.Certificate, error)) {
	if fn == nil {
		s.fallback.Store(nil)
		return
	}
	s.fallback.Store(&fn)
}

// Replace atomically publishes a new immutable SNI routing snapshot.
func (s *Store) Replace(entries []Entry, defaultSlot *Slot) {
	next := &snapshot{
		exact:       make(map[string]*Slot, len(entries)),
		wildcard:    make(map[string]*Slot),
		ipExact:     make(map[netip.Addr]*Slot),
		defaultSlot: defaultSlot,
	}
	for _, e := range entries {
		if e.Slot == nil {
			continue
		}
		for _, d := range e.DNSNames {
			norm := normalizedDNSPattern(d)
			if norm == "" {
				continue
			}
			if suffix, wild := strings.CutPrefix(norm, "*."); wild {
				next.wildcard[suffix] = e.Slot
			} else {
				next.exact[norm] = e.Slot
			}
		}
		for _, rawIP := range e.IPs {
			if addr, err := netip.ParseAddr(strings.TrimSpace(rawIP)); err == nil && addr.Zone() == "" {
				next.ipExact[addr.Unmap()] = e.Slot
			}
		}
	}
	s.snap.Store(next)
}

// LookupCertificate resolves only explicit exact DNS, single-label wildcard DNS,
// or exact IP SAN matches without invoking Fallback or falling back to defaultSlot.
func (s *Store) LookupCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	return lookupInSnapshot(s.snap.Load(), hello)
}

func lookupInSnapshot(snap *snapshot, hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if snap != nil && hello != nil && hello.ServerName != "" {
		sni := normalizeSNIFast(hello.ServerName)
		if slot := snap.exact[sni]; slot != nil {
			if cert := slot.Load(); cert != nil {
				return cert, nil
			}
		}
		// An IP literal belongs only to the IP index, even if its textual
		// suffix happens to match a DNS wildcard. Keep ordinary DNS lookups
		// off the IP parser.
		if sni != "" && ((sni[0] >= '0' && sni[0] <= '9') || strings.IndexByte(sni, ':') >= 0) {
			if addr, err := netip.ParseAddr(sni); err == nil {
				if slot := snap.ipExact[addr.Unmap()]; slot != nil {
					if cert := slot.Load(); cert != nil {
						return cert, nil
					}
				}
				return nil, ErrNoCertificate
			}
		}
		if dot := strings.IndexByte(sni, '.'); dot > 0 && dot+1 < len(sni) && len(sni) <= 253 {
			if slot := snap.wildcard[sni[dot+1:]]; slot != nil && validWildcardLabel(sni[:dot]) {
				if cert := slot.Load(); cert != nil {
					return cert, nil
				}
			}
		}
	}
	return nil, ErrNoCertificate
}

// GetCertificate resolves the best matching certificate without taking any lock.
// Exact DNS/IP matches win over single-label wildcard matches, which win over Fallback and Default.
func (s *Store) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	snap := s.snap.Load()
	if cert, err := lookupInSnapshot(snap, hello); err == nil && cert != nil {
		return cert, nil
	}
	if fb := s.fallback.Load(); fb != nil && *fb != nil {
		cert, err := (*fb)(hello)
		if err != nil && !errors.Is(err, ErrNoCertificate) {
			return nil, err
		}
		if err == nil && cert != nil {
			return cert, nil
		}
	}
	if snap != nil && snap.defaultSlot != nil {
		if cert := snap.defaultSlot.Load(); cert != nil {
			return cert, nil
		}
	}
	return nil, ErrNoCertificate
}

// normalizedDNSPattern accepts a single trailing root dot, never collapses
// empty labels, and lowercases only after validation against the ASCII grammar.
func normalizedDNSPattern(raw string) string {
	name := strings.TrimSuffix(strings.TrimSpace(raw), ".")
	if !literalDNSName(name) {
		return ""
	}
	return strings.ToLower(name)
}

func validWildcardLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := range len(label) {
		c := label[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// normalizeSNIFast keeps the authority-input convenience without rewriting
// malformed DNS labels into different names. Host keys are ASCII.
func normalizeSNIFast(sni string) string {
	host := domainmatch.StripAuthority(sni)
	var upper bool
	for i := range len(host) {
		c := host[i]
		if c >= 0x80 {
			return ""
		}
		upper = upper || (c >= 'A' && c <= 'Z')
	}
	if upper {
		return strings.ToLower(host)
	}
	return host
}
