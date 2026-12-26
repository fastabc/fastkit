package tlsstore

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"time"
)

// VerifyPolicy specifies the certificate purpose and identity independently
// of its host's authorization and routing policy. Zero Usage is ServerAuth;
// use ClientAuth explicitly to verify a client chain without hostname.
// Set AllowAnyServerName with ServerAuth only when verifying a server chain
// by TrustRoots, EKU, non-CA leaf, and validity without binding a fixed SNI
// (mutually exclusive with ServerName and ExactDNSName).
type VerifyPolicy struct {
	ServerName            string
	ExactDNSName          string // requires a literal DNS SAN, including "*.example.test"
	AllowAnyServerName    bool
	TrustRoots            *x509.CertPool
	Now                   time.Time
	Usage                 x509.ExtKeyUsage
	RequirePresentedChain bool
}

// VerifiedPair describes the actual DER leaf and trusted verification path.
// Validity covers every CA in the selected path. Treat the result read-only.
// SHA256Fingerprint is encoded as 64 lowercase hexadecimal characters.
type VerifiedPair struct {
	Leaf                *x509.Certificate
	Chain               []*x509.Certificate
	NotBefore, NotAfter time.Time
	SHA256Fingerprint   string
}

func parsePresented(pair *tls.Certificate) ([]*x509.Certificate, error) {
	if pair == nil || len(pair.Certificate) == 0 || len(pair.Certificate) > MaxPresentedChainLength {
		return nil, errors.New("tlsstore: invalid TLS certificate chain length")
	}
	certs := make([]*x509.Certificate, 0, len(pair.Certificate))
	total := 0
	for _, der := range pair.Certificate {
		if len(der) > MaxCertificatePEMBytes-total {
			return nil, errors.New("tlsstore: invalid TLS certificate chain size")
		}
		total += len(der)
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, errors.New("tlsstore: invalid TLS certificate DER")
		}
		certs = append(certs, c)
	}
	return certs, nil
}

func verifyKey(pair *tls.Certificate, leaf *x509.Certificate) error {
	signer, ok := pair.PrivateKey.(crypto.Signer)
	if !ok || signer == nil || (reflect.ValueOf(signer).Kind() == reflect.Pointer && reflect.ValueOf(signer).IsNil()) {
		return errors.New("tlsstore: private signing key required")
	}
	// Ed25519 is a slice-backed standard signer. Its Public method assumes
	// a full private key, which need not hold for a caller-built TLS pair.
	if k, ok := signer.(*ed25519.PrivateKey); ok {
		signer = *k
	}
	if k, ok := signer.(ed25519.PrivateKey); ok && len(k) != ed25519.PrivateKeySize {
		return errors.New("tlsstore: invalid Ed25519 private key length")
	}
	der, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil || !bytes.Equal(der, leaf.RawSubjectPublicKeyInfo) {
		return errors.New("tlsstore: certificate/key pair does not match")
	}
	return nil
}

func presentedPath(certs []*x509.Certificate) error {
	for i := 1; i < len(certs); i++ {
		prev, issuer := certs[i-1], certs[i]
		if bytes.Equal(prev.Raw, issuer.Raw) || !bytes.Equal(prev.RawIssuer, issuer.RawSubject) || prev.CheckSignatureFrom(issuer) != nil {
			return errors.New("tlsstore: presented chain must be ordered and leaf-first")
		}
	}
	return nil
}

func validity(certs []*x509.Certificate, now time.Time) (time.Time, time.Time, bool) {
	if len(certs) == 0 || now.IsZero() {
		return time.Time{}, time.Time{}, false
	}
	begin, end := certs[0].NotBefore, certs[0].NotAfter
	for _, c := range certs {
		if c.NotBefore.After(begin) {
			begin = c.NotBefore
		}
		if c.NotAfter.Before(end) {
			end = c.NotAfter
		}
	}
	return begin, end, !now.Before(begin) && now.Before(end)
}

// validateLocalLeaf permits legacy self-signed end-entity certificates that
// carry CA constraints. This exception is solely for local, non-trust-asserting
// inspection/export/slots. A normal CA chain can never install its issuer as
// the leaf. VerifyPair always rejects any CA leaf.
func validateLocalLeaf(certs []*x509.Certificate) error {
	leaf := certs[0]
	if !leaf.IsCA {
		return nil
	}
	if len(certs) == 1 && len(leaf.DNSNames)+len(leaf.IPAddresses) > 0 &&
		slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) &&
		bytes.Equal(leaf.RawIssuer, leaf.RawSubject) &&
		leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature) == nil {
		return nil
	}
	return errors.New("tlsstore: invalid TLS end-entity certificate")
}

// VerifyPresentedCertificates checks ordered signatures and the half-open
// validity of a bounded PEM chain without requiring a private key or trust
// store. It is appropriate for public-only file export, not HTTPS trust.
func VerifyPresentedCertificates(raw []byte, now time.Time) ([]*x509.Certificate, error) {
	certs, err := ParseCertificatePEM(raw)
	if err != nil {
		return nil, err
	}
	if err := validateLocalLeaf(certs); err != nil {
		return nil, err
	}
	if err := presentedPath(certs); err != nil {
		return nil, err
	}
	if _, _, ok := validity(certs, now); !ok {
		return nil, errors.New("tlsstore: presented certificate chain is not currently valid")
	}
	return certs, nil
}

// ErrPresentedValidityWindow identifies an otherwise structurally valid pair
// outside its nonempty presented-chain validity intersection. It is not a
// successful verification and must never authorize serving the certificate.
var ErrPresentedValidityWindow = errors.New("tlsstore: presented certificate chain is not currently valid")

// PresentedValidity verifies key matching, order/signatures, and half-open
// validity of the supplied chain. It is deliberately NOT a trust check;
// callers publishing to a specific HTTPS origin must use VerifyPair as well.
// On ErrPresentedValidityWindow the nonzero bounds may be used for renewal;
// structural, disjoint and invalid-clock errors return zero bounds.
func PresentedValidity(pair *tls.Certificate, now time.Time) (time.Time, time.Time, error) {
	certs, err := parsePresented(pair)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if err = validateLocalLeaf(certs); err != nil {
		return time.Time{}, time.Time{}, err
	}
	if err = verifyKey(pair, certs[0]); err != nil {
		return time.Time{}, time.Time{}, err
	}
	if err = presentedPath(certs); err != nil {
		return time.Time{}, time.Time{}, err
	}
	begin, end, ok := validity(certs, now)
	if begin.IsZero() || end.IsZero() || !begin.Before(end) {
		return time.Time{}, time.Time{}, errors.New("tlsstore: invalid clock or empty presented-chain validity window")
	}
	if !ok {
		return begin, end, ErrPresentedValidityWindow
	}
	return begin, end, nil
}

func literalDNSName(name string) bool {
	if len(name) > 253 {
		return false
	}
	suffix := strings.TrimPrefix(name, "*.")
	if mayBeIPLiteral(suffix) {
		if _, err := netip.ParseAddr(suffix); err == nil {
			return false
		}
	}
	return validDNSLabels(suffix)
}

// VerifyPair verifies the key, actual DER leaf, requested DNS/IP identity,
// usage and trust path. RequirePresentedChain rejects extraneous, redundant
// or reordered material: the complete presented chain must be a prefix of a
// verified path. Nil TrustRoots selects system trust. ExactDNSName is a
// literal SAN check, not a hostname-match substitution. If it is a wildcard
// and ServerName is omitted, a representative concrete subdomain is verified.
func VerifyPair(pair *tls.Certificate, policy VerifyPolicy) (VerifiedPair, error) {
	fail := func(reason string) (VerifiedPair, error) { return VerifiedPair{}, errors.New("tlsstore: " + reason) }
	if policy.Now.IsZero() {
		return fail("verification time is required")
	}
	usage := policy.Usage
	if usage == 0 {
		usage = x509.ExtKeyUsageServerAuth
	}
	if usage != x509.ExtKeyUsageServerAuth && usage != x509.ExtKeyUsageClientAuth {
		return fail("unsupported TLS verification usage")
	}
	certs, err := parsePresented(pair)
	if err != nil {
		return VerifiedPair{}, err
	}
	leaf := certs[0]
	if leaf.IsCA {
		return fail("invalid TLS end-entity certificate")
	}
	if err = verifyKey(pair, leaf); err != nil {
		return VerifiedPair{}, err
	}
	if policy.AllowAnyServerName && usage != x509.ExtKeyUsageServerAuth {
		return fail("AllowAnyServerName requires server authentication usage")
	}
	if policy.AllowAnyServerName && (policy.ServerName != "" || policy.ExactDNSName != "") {
		return fail("AllowAnyServerName cannot be combined with ServerName or ExactDNSName")
	}
	host := policy.ServerName
	if policy.ExactDNSName != "" {
		if !literalDNSName(policy.ExactDNSName) {
			return fail("invalid literal DNS SAN")
		}
		found := false
		for _, name := range leaf.DNSNames {
			if len(name) == len(policy.ExactDNSName) && strings.EqualFold(name, policy.ExactDNSName) {
				found = true
				break
			}
		}
		if !found {
			return fail("required literal DNS SAN missing")
		}
		if host == "" {
			host = policy.ExactDNSName
			if suffix, ok := strings.CutPrefix(host, "*."); ok {
				// One label, the same length as "*", so a legal 253-byte
				// identity remains a legal hostname during verification.
				host = "x." + suffix
			}
		}
	}
	if host != "" && !ValidServerName(host) || (host == "" && usage == x509.ExtKeyUsageServerAuth && !policy.AllowAnyServerName) {
		return fail("invalid or missing TLS server name")
	}
	if policy.RequirePresentedChain {
		if err = presentedPath(certs); err != nil {
			return VerifiedPair{}, err
		}
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	chains, err := leaf.Verify(x509.VerifyOptions{DNSName: host, Intermediates: inter, Roots: policy.TrustRoots, CurrentTime: policy.Now, KeyUsages: []x509.ExtKeyUsage{usage}})
	if err != nil {
		return fail("server name, validity, usage or certificate chain verification failed")
	}
	var best VerifiedPair
	for _, chain := range chains {
		if policy.RequirePresentedChain {
			if len(chain) < len(certs) {
				continue
			}
			match := true
			for i, c := range certs {
				if !bytes.Equal(c.Raw, chain[i].Raw) {
					match = false
					break
				}
			}
			if !match {
				continue
			}
		}
		begin, end, ok := validity(chain, policy.Now)
		if ok && end.After(best.NotAfter) {
			best = VerifiedPair{Leaf: leaf, Chain: chain, NotBefore: begin, NotAfter: end}
		}
	}
	if best.NotAfter.IsZero() {
		return fail("certificate chain is not currently valid or does not include all presented certificates")
	}
	digest := sha256.Sum256(leaf.Raw)
	best.SHA256Fingerprint = hex.EncodeToString(digest[:])
	return best, nil
}

// VerifyServerCertificate is the strict single-origin serving policy. Its
// returned interval includes every CA in a fully verified presented path.
func VerifyServerCertificate(pair *tls.Certificate, hostname string, roots *x509.CertPool, now time.Time) (time.Time, time.Time, error) {
	v, err := VerifyPair(pair, VerifyPolicy{ServerName: hostname, TrustRoots: roots, Now: now, RequirePresentedChain: true})
	return v.NotBefore, v.NotAfter, err
}

func mayBeIPLiteral(s string) bool {
	return len(s) > 0 && ((s[0] >= '0' && s[0] <= '9' && s[len(s)-1] >= '0' && s[len(s)-1] <= '9') || strings.IndexByte(s, ':') >= 0)
}

func validDNSLabels(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for rest := host; ; {
		part := rest
		dot := strings.IndexByte(rest, '.')
		if dot >= 0 {
			part = rest[:dot]
		}
		if len(part) == 0 || len(part) > 63 || part[0] == '-' || part[len(part)-1] == '-' {
			return false
		}
		for i := range len(part) {
			c := part[i]
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
		if dot < 0 {
			return true
		}
		rest = rest[dot+1:]
	}
}

// ValidServerName reports whether host is one concrete DNS hostname (ASCII
// labels, not a wildcard or a URL) or an IP literal without a zone.
func ValidServerName(host string) bool {
	if mayBeIPLiteral(host) {
		if ip, err := netip.ParseAddr(host); err == nil {
			return ip.Zone() == ""
		}
	}
	return validDNSLabels(host)
}
