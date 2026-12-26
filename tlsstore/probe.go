package tlsstore

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/netip"
	"slices"
	"time"
)

// ProbeServing verifies the complete DER chain actively served on an explicit
// local loopback TLS listener. It never promotes a file or reports adoption:
// those remain the host's responsibility.
func ProbeServing(ctx context.Context, address, hostname string, roots *x509.CertPool, expectedChain [][]byte, timeout time.Duration) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || ap.Port() == 0 || ap.Addr().Zone() != "" || !ap.Addr().Unmap().IsLoopback() || !ValidServerName(hostname) || len(expectedChain) == 0 || len(expectedChain) > MaxPresentedChainLength {
		return errors.New("tlsstore: invalid loopback TLS serving probe")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: timeout}, Config: &tls.Config{MinVersion: tls.VersionTLS12, ServerName: hostname, RootCAs: roots}}
	conn, err := d.DialContext(ctx, "tcp", address)
	if err != nil {
		return errors.New("tlsstore: loopback TLS adoption probe failed")
	}
	defer func() { _ = conn.Close() }()
	actual := conn.(*tls.Conn).ConnectionState().PeerCertificates
	if len(actual) == 0 || actual[0].IsCA {
		return errors.New("tlsstore: listener presented a CA leaf")
	}
	if err := presentedPath(actual); err != nil {
		return err
	}
	if _, _, ok := validity(actual, time.Now()); !ok {
		return errors.New("tlsstore: listener presented an invalid certificate chain")
	}
	if !slices.EqualFunc(actual, expectedChain, func(got *x509.Certificate, want []byte) bool { return bytes.Equal(got.Raw, want) }) {
		return errors.New("tlsstore: listener has not adopted the complete certificate chain")
	}
	return nil
}
