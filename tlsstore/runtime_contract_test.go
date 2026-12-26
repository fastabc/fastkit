package tlsstore_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/fastabc/fastkit/tlsstore"
)

func TestACMEWrapperPreservesOrdinaryTLSWithoutALPN(t *testing.T) {
	pair := makeCert(t, []string{"svc.test"}, 1)
	roots := x509.NewCertPool()
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots.AddCert(leaf)
	base := &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	enabled := tlsstore.InstallACMEHandshake(base, func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &pair, nil })
	disabled := tlsstore.InstallACMEHandshake(base, nil)
	for name, cfg := range map[string]*tls.Config{"enabled": enabled, "disabled": disabled} {
		t.Run(name, func(t *testing.T) {
			server, client := net.Pipe()
			t.Cleanup(func() { _ = server.Close(); _ = client.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			errCh := make(chan error, 1)
			go func() { errCh <- tls.Server(server, cfg).HandshakeContext(ctx) }()
			c := tls.Client(client, &tls.Config{ServerName: "svc.test", RootCAs: roots, NextProtos: []string{"http/1.1"}})
			if err := c.HandshakeContext(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-errCh; err != nil || c.ConnectionState().NegotiatedProtocol != "" {
				t.Fatalf("unexpected ordinary TLS negotiation: protocol=%q, err=%v", c.ConnectionState().NegotiatedProtocol, err)
			}
		})
	}
}

func TestIPAndDNSRoutesAreDistinct(t *testing.T) {
	now := time.Now().Add(-time.Minute)
	ip := makeSelfSignedCert(t, nil, []netip.Addr{netip.MustParseAddr("192.0.2.7")}, now, 1)
	wildcard := makeCert(t, []string{"*.0.2.7"}, 1)
	ipSlot, err := tlsstore.NewSlot(&ip, tlsstore.SlotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wildcardSlot, err := tlsstore.NewSlot(&wildcard, tlsstore.SlotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	store := tlsstore.NewStore()
	store.Replace([]tlsstore.Entry{{IPs: []string{"192.0.2.7"}, Slot: ipSlot}, {DNSNames: []string{"*.0.2.7"}, Slot: wildcardSlot}}, nil)
	cert, err := store.LookupCertificate(&tls.ClientHelloInfo{ServerName: "192.0.2.7"})
	if err != nil {
		t.Fatal(err)
	}
	requireLeaf(t, cert, &ip)
	if _, err := store.LookupCertificate(&tls.ClientHelloInfo{ServerName: "198.0.2.7"}); !errors.Is(err, tlsstore.ErrNoCertificate) {
		t.Fatalf("unregistered IP selected a DNS route: %v", err)
	}
}

func TestStoreFallbackDistinguishesMissFromFailure(t *testing.T) {
	pair := makeCert(t, []string{"default.test"}, 1)
	slot, err := tlsstore.NewSlot(&pair, tlsstore.SlotOptions{})
	if err != nil {
		t.Fatal(err)
	}
	store := tlsstore.NewStore()
	store.Replace(nil, slot)
	hello := &tls.ClientHelloInfo{ServerName: "other.test"}
	unavailable := errors.New("provider unavailable")
	store.SetFallback(func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return nil, unavailable })
	if cert, err := store.GetCertificate(hello); cert != nil || !errors.Is(err, unavailable) {
		t.Errorf("provider failure was lost: cert-present=%v err=%v", cert != nil, err)
	}
	for _, miss := range []error{nil, tlsstore.ErrNoCertificate} {
		store.SetFallback(func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return nil, miss })
		cert, err := store.GetCertificate(hello)
		if err != nil {
			t.Fatal(err)
		}
		requireLeaf(t, cert, &pair)
	}
}

func TestTicketReloadCancellationRetainsLastGood(t *testing.T) {
	first := bytes.Repeat([]byte{1}, 32)
	replacement := bytes.Repeat([]byte{2}, 32)
	loads := 0
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	src, err := tlsstore.NewContextTicketKeySource(t.Context(), func(context.Context) ([]byte, error) {
		loads++
		if loads == 1 {
			return bytes.Clone(first), nil
		}
		cancel()
		return replacement, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	prev := src.Load()
	if err := src.Reload(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled reload returned %v", err)
	}
	if !slices.Equal(src.Load(), prev) {
		t.Error("canceled reload replaced the last good keys")
	}
	if !bytes.Equal(replacement, make([]byte, len(replacement))) {
		t.Error("loader buffer not cleared")
	}
}

func TestTicketReloadWaitHonorsDeadline(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	loads := 0
	src, err := tlsstore.NewContextTicketKeySource(t.Context(), func(context.Context) ([]byte, error) {
		loads++
		if loads == 2 {
			close(entered)
			<-release
		}
		return bytes.Repeat([]byte{1}, 32), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	one, two := make(chan error, 1), make(chan error, 1)
	go func() { one <- src.Reload(t.Context()) }()
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	go func() { two <- src.Reload(ctx) }()
	select {
	case err := <-two:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("waiting reload = %v", err)
		}
	case <-time.After(time.Second):
		t.Error("waiting reload did not honor its context")
	}
	close(release)
	if err := <-one; err != nil {
		t.Fatal(err)
	}
}

func TestSlotZeroValueAndNilReceiver(t *testing.T) {
	pair := makeCert(t, []string{"svc.test"}, 1)
	var slot tlsstore.Slot
	if slot.Load() != nil {
		t.Fatal("zero-value slot should be empty")
	}
	if err := slot.Verify(&pair); err != nil {
		t.Fatal(err)
	}
	rollback, err := slot.SwapVerified(&pair)
	if err != nil {
		t.Fatal(err)
	}
	requireLeaf(t, slot.Load(), &pair)
	rollback()
	if slot.Load() != nil {
		t.Fatal("rollback should restore the empty slot")
	}
	var absent *tlsstore.Slot
	if err := absent.Verify(&pair); err == nil {
		t.Fatal("nil slot unexpectedly verified a pair")
	}
}

func TestSNIAndExpectedDNSNormalization(t *testing.T) {
	pair := makeCert(t, []string{"svc.test", "*.example.test"}, 1)
	slot, err := tlsstore.NewSlot(&pair, tlsstore.SlotOptions{ExpectedDNSNames: []string{"SVC.TEST."}})
	if err != nil {
		t.Fatal(err)
	}
	store := tlsstore.NewStore()
	store.Replace([]tlsstore.Entry{{DNSNames: []string{"SVC.TEST.", "*.example.test"}, Slot: slot}}, nil)
	for _, name := range []string{"svc.test", "SVC.TEST.", "sub.example.test"} {
		if _, err := store.LookupCertificate(&tls.ClientHelloInfo{ServerName: name}); err != nil {
			t.Errorf("valid hostname %q: %v", name, err)
		}
	}
	for _, name := range []string{"SVC..TEST.", ".SVC.TEST", "invalid label.example.test", "-bad.example.test"} {
		if _, err := store.LookupCertificate(&tls.ClientHelloInfo{ServerName: name}); !errors.Is(err, tlsstore.ErrNoCertificate) {
			t.Errorf("invalid hostname %q mapped to a certificate", name)
		}
	}
	if _, err := tlsstore.NewSlot(&pair, tlsstore.SlotOptions{ExpectedDNSNames: []string{"SVC..TEST."}}); err == nil {
		t.Error("invalid expected name was silently rewritten")
	}
}
