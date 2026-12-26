package tlsstore

import (
	"crypto/tls"
	"errors"
	"net/netip"
	"strings"
	"sync/atomic"

	"github.com/fastabc/fastkit/domainmatch"
)

// ErrNoCertificate is returned when no matching certificate exists in Store
// and no Fallback callback is configured.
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
			norm := domainmatch.NormalizeDomain(d)
			if norm == "" {
				continue
			}
			if strings.HasPrefix(norm, "*.") {
				if len(norm) > 2 && !strings.Contains(norm[2:], "*") {
					next.wildcard[norm[2:]] = e.Slot
				}
			} else if !strings.Contains(norm, "*") {
				next.exact[norm] = e.Slot
			}
		}
		for _, rawIP := range e.IPs {
			if addr, err := netip.ParseAddr(strings.TrimSpace(rawIP)); err == nil {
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
		if dot := strings.IndexByte(sni, '.'); dot > 0 && dot+1 < len(sni) && strings.IndexByte(sni[:dot], '*') < 0 {
			if slot := snap.wildcard[sni[dot+1:]]; slot != nil {
				if cert := slot.Load(); cert != nil {
					return cert, nil
				}
			}
		}
		if len(snap.ipExact) > 0 {
			if addr, err := netip.ParseAddr(sni); err == nil {
				if slot := snap.ipExact[addr.Unmap()]; slot != nil {
					if cert := slot.Load(); cert != nil {
						return cert, nil
					}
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
		if cert, err := (*fb)(hello); err == nil && cert != nil {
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

// normalizeSNIFast avoids allocations for standard lowercase SNI hostnames without trailing dots.
func normalizeSNIFast(sni string) string {
	n := len(sni)
	if n > 0 && (sni[n-1] == '.' || sni[0] == '[') {
		return domainmatch.NormalizeDomain(domainmatch.StripAuthority(sni))
	}
	for i := range n {
		c := sni[i]
		if (c >= 'A' && c <= 'Z') || c <= ' ' || c == ':' {
			return domainmatch.NormalizeDomain(domainmatch.StripAuthority(sni))
		}
	}
	return sni
}
