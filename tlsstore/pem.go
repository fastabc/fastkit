package tlsstore

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
)

const (
	MaxCertificatePEMBytes  = 1 << 20
	MaxPrivateKeyPEMBytes   = 64 << 10
	MaxPresentedChainLength = 16
)

// takePEM requires a complete headerless PEM block at the front. The standard
// decoder may silently skip a malformed leading block while looking for one
// later in the input; that is unsuitable for security-sensitive material.
func takePEM(raw []byte) (*pem.Block, []byte, error) {
	bad := errors.New("tlsstore: invalid or incomplete PEM block")
	raw = bytes.TrimSpace(raw)
	if !bytes.HasPrefix(raw, []byte("-----BEGIN ")) {
		return nil, nil, bad
	}
	b, tail := pem.Decode(raw)
	if b == nil || len(b.Headers) != 0 || bytes.Count(raw[:len(raw)-len(tail)], []byte("-----BEGIN ")) != 1 {
		return nil, nil, bad
	}
	return b, bytes.TrimSpace(tail), nil
}

func parseCertificateBlocks(raw []byte, maxCount int) ([]*x509.Certificate, error) {
	if len(raw) == 0 || len(raw) > MaxCertificatePEMBytes {
		return nil, errors.New("tlsstore: invalid certificate PEM size")
	}
	certs := make([]*x509.Certificate, 0, 3)
	for rest := bytes.TrimSpace(raw); len(rest) > 0; {
		if len(certs) >= maxCount {
			return nil, errors.New("tlsstore: too many PEM certificates")
		}
		b, tail, err := takePEM(rest)
		if err != nil || b.Type != "CERTIFICATE" {
			return nil, errors.New("tlsstore: expected only complete certificate PEM blocks")
		}
		cert, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, errors.New("tlsstore: invalid certificate DER")
		}
		certs = append(certs, cert)
		rest = tail
	}
	if len(certs) == 0 {
		return nil, errors.New("tlsstore: empty certificate PEM")
	}
	return certs, nil
}

// ParseCertificatePEM parses one bounded presented chain without ignoring
// malformed prefixes, non-certificate blocks or trailing material.
func ParseCertificatePEM(raw []byte) ([]*x509.Certificate, error) {
	return parseCertificateBlocks(raw, MaxPresentedChainLength)
}

// ParseTrustRoots parses a bounded PEM bundle containing only CA certificates.
// These roots are explicit replacements for system roots.
func ParseTrustRoots(raw []byte) (*x509.CertPool, error) {
	certs, err := parseCertificateBlocks(raw, 1024)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	for _, cert := range certs {
		if !cert.IsCA {
			return nil, errors.New("tlsstore: trust bundle must contain CA certificates only")
		}
		roots.AddCert(cert)
	}
	return roots, nil
}

// ParseKeyPairStrict parses and pairs a bounded chain and exactly one
// supported unencrypted private key PEM block. The Leaf is parsed from actual
// DER. This establishes key correspondence, not trust or current validity.
func ParseKeyPairStrict(certPEM, keyPEM []byte) (tls.Certificate, error) {
	chain, err := ParseCertificatePEM(certPEM)
	if err != nil {
		return tls.Certificate{}, err
	}
	if len(keyPEM) == 0 || len(keyPEM) > MaxPrivateKeyPEMBytes {
		return tls.Certificate{}, errors.New("tlsstore: invalid private key PEM size")
	}
	b, tail, err := takePEM(keyPEM)
	if err != nil || len(tail) != 0 || (b.Type != "PRIVATE KEY" && b.Type != "RSA PRIVATE KEY" && b.Type != "EC PRIVATE KEY") {
		return tls.Certificate{}, errors.New("tlsstore: expected exactly one unencrypted private key PEM block")
	}
	// Let crypto/tls check the key against precisely the admitted leaf, not
	// a second scan of the original bundle which can skip indented blocks.
	// Populate the wire chain from the DER we actually inspected.
	defer clear(b.Bytes)
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: chain[0].Raw})
	pair, err := tls.X509KeyPair(leafPEM, bytes.TrimSpace(keyPEM))
	if err != nil {
		return tls.Certificate{}, errors.New("tlsstore: invalid certificate/key pair")
	}
	pair.Certificate = make([][]byte, len(chain))
	for i, cert := range chain {
		pair.Certificate[i] = cert.Raw
	}
	pair.Leaf = chain[0]
	return pair, nil
}

// CanonicalPEMChain returns the leaf and issuer PEM bytes from the actual DER.
func CanonicalPEMChain(pair *tls.Certificate) (leaf, chain, full []byte, errorValue error) {
	certs, err := parsePresented(pair)
	if err != nil {
		return nil, nil, nil, err
	}
	leaf = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certs[0].Raw})
	for _, cert := range certs[1:] {
		chain = append(chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
	}
	full = append(append([]byte(nil), leaf...), chain...)
	return leaf, chain, full, nil
}
