package tlsstore

import (
	"crypto/tls"
	"errors"
	"slices"
)

// ACMEALPNProtocol is the RFC 8737 ALPN token negotiated during TLS-ALPN-01 validation.
const ACMEALPNProtocol = "acme-tls/1"

// InstallACMEHandshake clones base, advertises acme-tls/1 in NextProtos, and
// intercepts exclusive acme-tls/1 handshakes via GetConfigForClient onto an
// isolated challenge *tls.Config (NoClientCert, SessionTicketsDisabled: true,
// MinVersion: TLS 1.2) so mTLS listeners do not break TLS-ALPN-01 validation.
// Mixed ALPN lists containing acme-tls/1 alongside other protocols are rejected.
// Normal TLS handshakes delegate unchanged to base.GetConfigForClient and
// base.GetCertificate.
func InstallACMEHandshake(base *tls.Config, challenge func(*tls.ClientHelloInfo) (*tls.Certificate, error)) *tls.Config {
	var cfg *tls.Config
	if base != nil {
		cfg = base.Clone()
	} else {
		cfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if !slices.Contains(cfg.NextProtos, ACMEALPNProtocol) {
		cfg.NextProtos = append(slices.Clone(cfg.NextProtos), ACMEALPNProtocol)
	}
	if challenge == nil {
		return cfg
	}
	challengeCfg := &tls.Config{
		MinVersion:             tls.VersionTLS12,
		ClientAuth:             tls.NoClientCert,
		SessionTicketsDisabled: true,
		NextProtos:             []string{ACMEALPNProtocol},
		GetCertificate:         challenge,
		Time:                   cfg.Time,
	}
	prevConfigForClient := cfg.GetConfigForClient
	cfg.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if hello != nil && slices.Contains(hello.SupportedProtos, ACMEALPNProtocol) {
			if len(hello.SupportedProtos) != 1 {
				return nil, errors.New("tlsstore: acme-tls/1 ALPN must not be combined with other protocols")
			}
			return challengeCfg, nil
		}
		if prevConfigForClient != nil {
			return prevConfigForClient(hello)
		}
		return nil, nil
	}
	return cfg
}
