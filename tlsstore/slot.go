// Package tlsstore provides lock-free immutable SNI certificate routing,
// atomic certificate slots with rollback and trust verification, strict
// PEM/X.509 pair verification, disk polling watchers, session ticket key
// rotation, loopback adoption probes, and RFC 8737 ALPN acme-tls/1 handshake
// isolation.
package tlsstore

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// SlotOptions configures verification and rollback guarantees for a Slot.
// StrictVerify verifies the complete presented validity window and ordered
// signatures, not a trust store. Setting TrustRoots additionally enforces full
// X.509 trust verification via VerifyPair (rejecting CA leaves, requiring
// ServerAuth EKU, and narrowing the cached validity window to the verified
// path including CAs).
type SlotOptions struct {
	StrictVerify              bool
	TrustRoots                *x509.CertPool
	EnforceNotBeforeMonotonic bool
	ExpectedDNSNames          []string
	ExpectedIPs               []string
	Now                       func() time.Time
}

type slotVersion struct {
	cert       *tls.Certificate
	begin, end time.Time
}

// Slot holds a single immutable TLS certificate generation, atomically
// replaceable. Its zero value is an empty Slot with default options. Returned
// certificates and the signer's private key must be treated as read-only.
type Slot struct {
	opts SlotOptions
	cur  atomic.Pointer[slotVersion]
}

func NewSlot(cert *tls.Certificate, opts SlotOptions) (*Slot, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.TrustRoots != nil {
		opts.TrustRoots = opts.TrustRoots.Clone()
	}
	opts.ExpectedDNSNames = slices.Clone(opts.ExpectedDNSNames)
	opts.ExpectedIPs = slices.Clone(opts.ExpectedIPs)
	s := &Slot{opts: opts}
	if cert != nil {
		v, err := s.prepare(cert)
		if err != nil {
			return nil, err
		}
		s.cur.Store(v)
	}
	return s, nil
}

// Load returns the installed certificate without locking or parsing. Slots
// with StrictVerify or TrustRoots return nil outside the cached half-open
// verified validity window.
func (s *Slot) Load() *tls.Certificate {
	if s == nil {
		return nil
	}
	v := s.cur.Load()
	if v == nil {
		return nil
	}
	if s.opts.StrictVerify || s.opts.TrustRoots != nil {
		now := s.opts.Now()
		if now.Before(v.begin) || !now.Before(v.end) {
			return nil
		}
	}
	return v.cert
}

func (s *Slot) Verify(cert *tls.Certificate) error { _, err := s.prepare(cert); return err }

func (s *Slot) prepare(cert *tls.Certificate) (*slotVersion, error) {
	if s == nil {
		return nil, errors.New("tlsstore: nil slot")
	}
	// Freeze DER and leaf metadata from the actual transmitted bytes, never
	// a caller-supplied Leaf that might describe another certificate.
	parsed, err := clonePair(cert)
	if err != nil {
		return nil, err
	}
	certs, err := parsePresented(parsed)
	if err != nil {
		return nil, err
	}
	leaf := certs[0]
	parsed.Leaf = leaf
	if err := validateLocalLeaf(certs); err != nil {
		return nil, err
	}
	if err := verifyKey(parsed, leaf); err != nil {
		return nil, err
	}
	v := &slotVersion{cert: parsed, begin: leaf.NotBefore, end: leaf.NotAfter}
	var now time.Time
	if s.opts.StrictVerify || s.opts.TrustRoots != nil {
		now = s.opts.Now()
	}
	if s.opts.StrictVerify {
		if err := presentedPath(certs); err != nil {
			return nil, err
		}
		begin, end, ok := validity(certs, now)
		if !ok {
			return nil, errors.New("tlsstore: certificate chain is not currently valid")
		}
		v.begin, v.end = begin, end
	}
	normDNS := make([]string, 0, len(s.opts.ExpectedDNSNames))
	for _, want := range s.opts.ExpectedDNSNames {
		norm := normalizedDNSPattern(want)
		if norm == "" {
			return nil, errors.New("tlsstore: invalid expected DNS SAN")
		}
		if strings.HasPrefix(norm, "*.") {
			if !slices.ContainsFunc(leaf.DNSNames, func(have string) bool { return strings.EqualFold(have, norm) }) {
				return nil, errors.New("tlsstore: certificate missing literal DNS SAN")
			}
		} else if err := leaf.VerifyHostname(norm); err != nil {
			return nil, errors.New("tlsstore: certificate missing expected DNS SAN")
		}
		normDNS = append(normDNS, norm)
	}
	normIPs := make([]string, 0, len(s.opts.ExpectedIPs))
	for _, want := range s.opts.ExpectedIPs {
		addr, err := netip.ParseAddr(want)
		if err != nil || addr.Zone() != "" {
			return nil, errors.New("tlsstore: invalid expected IP SAN")
		}
		ipStr := addr.Unmap().String()
		if err := leaf.VerifyHostname(ipStr); err != nil {
			return nil, errors.New("tlsstore: certificate missing expected IP SAN")
		}
		normIPs = append(normIPs, ipStr)
	}
	if s.opts.TrustRoots != nil {
		var policies []VerifyPolicy
		if len(normDNS) == 0 && len(normIPs) == 0 {
			policies = []VerifyPolicy{{
				AllowAnyServerName:    true,
				TrustRoots:            s.opts.TrustRoots,
				Now:                   now,
				RequirePresentedChain: true,
			}}
		} else {
			for _, name := range normDNS {
				p := VerifyPolicy{
					TrustRoots:            s.opts.TrustRoots,
					Now:                   now,
					RequirePresentedChain: true,
				}
				if strings.HasPrefix(name, "*.") {
					p.ExactDNSName = name
				} else {
					p.ServerName = name
				}
				policies = append(policies, p)
			}
			for _, ipStr := range normIPs {
				policies = append(policies, VerifyPolicy{
					ServerName:            ipStr,
					TrustRoots:            s.opts.TrustRoots,
					Now:                   now,
					RequirePresentedChain: true,
				})
			}
		}
		for i, policy := range policies {
			vp, err := VerifyPair(parsed, policy)
			if err != nil {
				return nil, err
			}
			if i == 0 && !s.opts.StrictVerify {
				v.begin, v.end = vp.NotBefore, vp.NotAfter
			} else {
				if vp.NotBefore.After(v.begin) {
					v.begin = vp.NotBefore
				}
				if vp.NotAfter.Before(v.end) {
					v.end = vp.NotAfter
				}
			}
		}
	}
	return v, nil
}

// SwapVerified verifies the replacement and performs one compare-and-swap.
// Its rollback is conditional on this exact installation still being active;
// a stale or repeated rollback cannot overwrite a subsequent generation.
func (s *Slot) SwapVerified(cert *tls.Certificate) (func(), error) {
	next, err := s.prepare(cert)
	if err != nil {
		return nil, err
	}
	for {
		prev := s.cur.Load()
		if s.opts.EnforceNotBeforeMonotonic && prev != nil && next.cert.Leaf.NotBefore.Before(prev.cert.Leaf.NotBefore) {
			return nil, fmt.Errorf("tlsstore: refusing certificate rollback (new notBefore=%s < current notBefore=%s)", next.cert.Leaf.NotBefore.UTC(), prev.cert.Leaf.NotBefore.UTC())
		}
		if s.cur.CompareAndSwap(prev, next) {
			return func() {
				var restored *slotVersion
				if prev != nil {
					cp := *prev
					restored = &cp
				}
				s.cur.CompareAndSwap(next, restored)
			}, nil
		}
	}
}

func clonePair(cert *tls.Certificate) (*tls.Certificate, error) {
	if cert == nil || len(cert.Certificate) == 0 {
		return nil, errors.New("tlsstore: empty certificate")
	}
	if len(cert.Certificate) > MaxPresentedChainLength {
		return nil, errors.New("tlsstore: certificate chain too large")
	}
	cp := *cert
	cp.Certificate = make([][]byte, len(cert.Certificate))
	total := 0
	for i, der := range cert.Certificate {
		if len(der) > MaxCertificatePEMBytes-total {
			return nil, errors.New("tlsstore: certificate chain too large")
		}
		total += len(der)
		cp.Certificate[i] = bytes.Clone(der)
	}
	cp.OCSPStaple = bytes.Clone(cert.OCSPStaple)
	cp.SignedCertificateTimestamps = make([][]byte, len(cert.SignedCertificateTimestamps))
	for i, b := range cert.SignedCertificateTimestamps {
		cp.SignedCertificateTimestamps[i] = bytes.Clone(b)
	}
	cp.SupportedSignatureAlgorithms = slices.Clone(cert.SupportedSignatureAlgorithms)
	cp.Leaf = nil // prepare sets this from the frozen DER, not caller metadata.
	return &cp, nil
}
