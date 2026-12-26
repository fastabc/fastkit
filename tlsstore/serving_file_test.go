package tlsstore

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/fastabc/fastkit/fsx"
)

type servingFixture struct {
	now       time.Time
	ca, inter *x509.Certificate
	issuer    ed25519.PrivateKey
	trust     *x509.CertPool
}

func issueServingFixture(t *testing.T, tmpl, parent *x509.Certificate, pub ed25519.PublicKey, signer ed25519.PrivateKey) *x509.Certificate {
	t.Helper()
	d, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(d)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newServingFixture(t *testing.T) *servingFixture {
	t.Helper()
	n := time.Now().UTC().Truncate(time.Second)
	caPub, caKey, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	pub, key, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	caT := x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test root"}, NotBefore: n.Add(-2 * time.Hour), NotAfter: n.Add(48 * time.Hour), BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign}
	ca := issueServingFixture(t, &caT, &caT, caPub, caKey)
	intT := caT
	intT.SerialNumber = big.NewInt(2)
	intT.Subject.CommonName = "test signer"
	intT.NotAfter = n.Add(time.Hour)
	inter := issueServingFixture(t, &intT, ca, pub, caKey)
	trust := x509.NewCertPool()
	trust.AddCert(ca)
	return &servingFixture{n, ca, inter, key, trust}
}

func (f *servingFixture) pair(t *testing.T, serial int64, name string, usage x509.ExtKeyUsage) ([]byte, []byte) {
	t.Helper()
	return f.pairNames(t, serial, []string{name}, usage)
}

func (f *servingFixture) pairNames(t *testing.T, serial int64, names []string, usage x509.ExtKeyUsage) ([]byte, []byte) {
	t.Helper()
	pub, key, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	tmpl := x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "test"}, NotBefore: f.now.Add(-time.Hour), NotAfter: f.now.Add(24 * time.Hour), BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}}
	for _, name := range names {
		if ip := net.ParseIP(name); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, name)
		}
	}
	c := issueServingFixture(t, &tmpl, f.inter, pub, f.issuer)
	leaf := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
	chain := append(leaf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.inter.Raw})...)
	d, e := x509.MarshalPKCS8PrivateKey(key)
	if e != nil {
		t.Fatal(e)
	}
	return chain, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: d})
}

func writeServingPair(t *testing.T, dir string, cert, key []byte) {
	t.Helper()
	if e := os.MkdirAll(dir, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(dir, "cert.pem"), cert, 0644); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(dir, "key.pem"), key, 0600); e != nil {
		t.Fatal(e)
	}
}

func servingOptions(dir string, trust *x509.CertPool) ServingFileOptions {
	return ServingFileOptions{CertPath: filepath.Join(dir, "cert.pem"), KeyPath: filepath.Join(dir, "key.pem"), TrustRoots: trust, ServerName: "control.test"}
}

func mustServe(t *testing.T, o ServingFileOptions) *ServingFileSource {
	t.Helper()
	s, e := NewServingFileSource(o)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(s.Stop)
	return s
}

// A fresh real handshake, not a direct callback; IP literals omit SNI.
func handshakeServing(t *testing.T, s *ServingFileSource, host string, roots *x509.CertPool) (int64, error) {
	t.Helper()
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	_ = a.SetDeadline(time.Now().Add(3 * time.Second))
	_ = b.SetDeadline(time.Now().Add(3 * time.Second))
	server := tls.Server(a, &tls.Config{GetCertificate: s.GetCertificate, MinVersion: tls.VersionTLS12})
	client := tls.Client(b, &tls.Config{RootCAs: roots, ServerName: host, MinVersion: tls.VersionTLS12})
	ch := make(chan error, 1)
	go func() { ch <- server.Handshake() }()
	err := client.Handshake()
	_ = b.Close()
	se := <-ch
	if err != nil {
		return 0, err
	}
	if se != nil {
		return 0, se
	}
	return client.ConnectionState().PeerCertificates[0].SerialNumber.Int64(), nil
}

func TestServingFileSourceReloadAndExpiry(t *testing.T) {
	f := newServingFixture(t)
	dir := t.TempDir()
	c1, k1 := f.pair(t, 11, "control.test", x509.ExtKeyUsageServerAuth)
	c2, k2 := f.pair(t, 12, "control.test", x509.ExtKeyUsageServerAuth)
	writeServingPair(t, dir, c1, k1)
	opts := servingOptions(dir, f.trust)
	s := mustServe(t, opts)
	if serial, e := handshakeServing(t, s, "control.test", f.trust); e != nil || serial != 11 {
		t.Fatalf("initial handshake: %v %v", serial, e)
	}
	for _, x := range []string{"", "wrong.test", "sub.control.test"} {
		if _, e := s.GetCertificate(&tls.ClientHelloInfo{ServerName: x}); e == nil {
			t.Errorf("accepted unexpected SNI %q", x)
		}
	}
	if _, e := handshakeServing(t, s, "wrong.test", f.trust); e == nil {
		t.Fatal("unexpected SNI handshake succeeded")
	}
	beforeC, _ := os.Stat(opts.CertPath)
	beforeK, _ := os.Stat(opts.KeyPath)
	if len(c1) != len(c2) || len(k1) != len(k2) {
		t.Fatal("rotation fixture must have equal lengths")
	}
	writeServingPair(t, dir, c2, k2)
	if e := os.Chtimes(opts.CertPath, beforeC.ModTime(), beforeC.ModTime()); e != nil {
		t.Fatal(e)
	}
	if e := os.Chtimes(opts.KeyPath, beforeK.ModTime(), beforeK.ModTime()); e != nil {
		t.Fatal(e)
	}
	if e := s.reload(); e != nil {
		t.Fatal(e)
	}
	if serial, e := handshakeServing(t, s, "control.test", f.trust); e != nil || serial != 12 {
		t.Fatalf("rotation: %v %v", serial, e)
	}
	writeServingPair(t, dir, c1, k2)
	if e := s.reload(); e == nil {
		t.Fatal("mismatched key accepted")
	}
	if serial, e := handshakeServing(t, s, "control.test", f.trust); e != nil || serial != 12 {
		t.Fatalf("last good: %v %v", serial, e)
	}
	if runtime.GOOS != "windows" {
		// A digest hit must not bypass a newly unsafe permission mode.
		writeServingPair(t, dir, c2, k2)
		if err := os.Chmod(opts.KeyPath, 0644); err != nil {
			t.Fatal(err)
		}
		if err := s.reload(); err == nil {
			t.Fatal("unchanged unsafe key accepted")
		}
		if n, err := handshakeServing(t, s, "control.test", f.trust); err != nil || n != 12 {
			t.Fatalf("lost last good after permission rejection: %d %v", n, err)
		}
		if err := os.Chmod(opts.KeyPath, 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.reload(); err != nil {
			t.Fatalf("permissions restored: %v", err)
		}
	}
	s.now = func() time.Time { return f.inter.NotAfter }
	if s.Ready() {
		t.Fatal("remained ready after intermediate expiry")
	}
	if _, e := handshakeServing(t, s, "control.test", f.trust); e == nil {
		t.Fatal("served expired intermediate")
	}
}

func TestServingFileSourceAdmission(t *testing.T) {
	f := newServingFixture(t)
	dir := t.TempDir()
	cert, key := f.pair(t, 22, "control.test", x509.ExtKeyUsageServerAuth)
	opts := servingOptions(dir, f.trust)
	writeServingPair(t, dir, cert, key)
	reject := func(o ServingFileOptions) {
		t.Helper()
		if s, e := NewServingFileSource(o); e == nil {
			s.Stop()
			t.Fatal("unexpectedly accepted candidate")
		}
	}
	bad := opts
	bad.ServerName = "other.test"
	reject(bad)
	bad = opts
	bad.TrustRoots = x509.NewCertPool()
	reject(bad)
	bad = opts
	bad.Owner = fsx.OwnerPolicy(99)
	reject(bad)
	leaf, _ := pem.Decode(cert)
	writeServingPair(t, dir, pem.EncodeToMemory(leaf), key)
	reject(opts)
	wc, wk := f.pair(t, 23, "control.test", x509.ExtKeyUsageClientAuth)
	writeServingPair(t, dir, wc, wk)
	reject(opts)
	if runtime.GOOS != "windows" {
		writeServingPair(t, dir, cert, key)
		if e := os.Chmod(opts.KeyPath, 0644); e != nil {
			t.Fatal(e)
		}
		reject(opts)
		if e := os.Chmod(opts.KeyPath, 0640); e != nil {
			t.Fatal(e)
		}
		owned := opts
		owned.Owner = fsx.OwnerCurrentUser
		s := mustServe(t, owned)
		if !s.Ready() {
			t.Fatal("group read with current user owner not accepted")
		}
	}
	ip := t.TempDir()
	c, k := f.pair(t, 24, "127.0.0.1", x509.ExtKeyUsageServerAuth)
	writeServingPair(t, ip, c, k)
	o := servingOptions(ip, f.trust)
	o.ServerName = "127.0.0.1"
	o.Owner = fsx.OwnerCurrentUserOrRoot
	s := mustServe(t, o)
	if n, e := handshakeServing(t, s, "127.0.0.1", f.trust); n != 24 || e != nil {
		t.Fatalf("ip SNI: %v %v", n, e)
	}
}

func TestServingFileSourceVersionedGeneration(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink setup requires privileges")
	}
	f := newServingFixture(t)
	dir := t.TempDir()
	out := t.TempDir()
	c1, k1 := f.pair(t, 31, "control.test", x509.ExtKeyUsageServerAuth)
	c2, k2 := f.pair(t, 32, "control.test", x509.ExtKeyUsageServerAuth)
	writeServingPair(t, filepath.Join(dir, "versions", "v1"), c1, k1)
	writeServingPair(t, filepath.Join(dir, "versions", "v2"), c2, k2)
	writeServingPair(t, out, c1, k1)
	current := filepath.Join(dir, "current")
	switchTo := func(dest string) {
		t.Helper()
		tmp := filepath.Join(dir, ".next")
		if e := os.Symlink(dest, tmp); e != nil {
			t.Fatal(e)
		}
		if e := os.Rename(tmp, current); e != nil {
			t.Fatal(e)
		}
	}
	switchTo("versions/v1")
	o := servingOptions(current, f.trust)
	if s, e := NewServingFileSource(o); e == nil {
		s.Stop()
		t.Fatal("unpinned symlink root accepted")
	}
	o.RootDir = dir
	s := mustServe(t, o)
	switchTo("versions/v2")
	if e := s.reload(); e != nil {
		t.Fatal(e)
	}
	v, e := handshakeServing(t, s, "control.test", f.trust)
	if e != nil || v != 32 {
		t.Fatalf("version switch: %d %v", v, e)
	}
	switchTo(out)
	if e := s.reload(); e == nil {
		t.Fatal("out-of-root symlink accepted")
	}
	if n, e := handshakeServing(t, s, "control.test", f.trust); n != 32 || e != nil {
		t.Fatalf("retained %v %v", n, e)
	}
	// Readers must not reopen a published key via an individual file symlink.
	v3 := filepath.Join(dir, "versions", "v3")
	if e := os.Mkdir(v3, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(v3, "cert.pem"), c1, 0644); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(filepath.Join(out, "key.pem"), filepath.Join(v3, "key.pem")); e != nil {
		t.Fatal(e)
	}
	switchTo("versions/v3")
	if e := s.reload(); e == nil {
		t.Fatal("symlink key accepted")
	}
}

func TestServingFileSourcePollingLifecycle(t *testing.T) {
	f := newServingFixture(t)
	dir := t.TempDir()
	c, k := f.pair(t, 41, "control.test", x509.ExtKeyUsageServerAuth)
	writeServingPair(t, dir, c, k)
	o := servingOptions(dir, f.trust)
	o.Interval = 5 * time.Millisecond
	failures := make(chan error, 1)
	o.OnError = func(e error) {
		select {
		case failures <- e:
		default:
		}
	}
	s := mustServe(t, o)
	s.Start(context.Background())
	c, k = f.pair(t, 42, "control.test", x509.ExtKeyUsageServerAuth)
	writeServingPair(t, dir, c, k)
	until := time.Now().Add(3 * time.Second)
	for {
		v, e := handshakeServing(t, s, "control.test", f.trust)
		if e == nil && v == 42 {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("hot reload timeout: %v %v", v, e)
		}
		time.Sleep(5 * time.Millisecond)
	}
	writeServingPair(t, dir, []byte("invalid"), k)
	select {
	case <-failures:
	case <-time.After(2 * time.Second):
		t.Fatal("no rejection callback")
	}
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.Start(context.Background())
			if i%2 == 0 {
				s.Stop()
			}
			_ = s.Ready()
			_, _ = s.GetCertificate(&tls.ClientHelloInfo{ServerName: "control.test"})
		}()
	}
	wg.Wait()
	s.Stop()
	s.Start(context.Background())
	if s.Ready() {
		t.Fatal("stopped source still ready")
	}
}

// Continually flip a single relative link while reading: each successful
// candidate must use one directory descriptor. A transient generation lookup
// failure must retain the previously verified pair.
func TestServingFileConcurrentPublication(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("atomic directory symlink replacement is unsupported; see TestOpenServingFileSourceVersionedAndDisabled")
	}
	f := newServingFixture(t)
	dir := t.TempDir()
	for i, name := range []string{"a", "b"} {
		c, k := f.pair(t, int64(51+i), "control.test", x509.ExtKeyUsageServerAuth)
		writeServingPair(t, filepath.Join(dir, name), c, k)
	}
	const cur = "current"
	current := filepath.Join(dir, cur)
	if e := os.Symlink("a", current); e != nil {
		t.Fatal(e)
	}
	o := servingOptions(current, f.trust)
	o.RootDir = dir
	s := mustServe(t, o)
	publish := func(target string) error {
		temp := filepath.Join(dir, ".next")
		if err := os.Symlink(target, temp); err != nil {
			return err
		}
		return os.Rename(temp, current)
	}
	stop := make(chan struct{})
	done := make(chan error, 1)
	publishing := make(chan struct{})
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			if err := publish([]string{"b", "a"}[i%2]); err != nil {
				done <- err
				return
			}
			if i == 0 {
				close(publishing)
			}
		}
	}()
	stopPublishing := sync.OnceFunc(func() {
		close(stop)
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	defer stopPublishing()
	select {
	case <-publishing:
	case <-time.After(3 * time.Second):
		t.Fatal("publisher did not start")
	}
	for range 64 {
		before := s.snapshot.Load()
		err := s.reload()
		if err != nil {
			if !errors.Is(err, errOpenServingGeneration) {
				t.Fatalf("mixed or invalid generation: %v", err)
			}
			if s.snapshot.Load() != before {
				t.Fatal("failed generation lookup changed the active pair")
			}
		}
		serial, err := handshakeServing(t, s, "control.test", f.trust)
		if err != nil || (serial != 51 && serial != 52) {
			t.Fatalf("invalid serving generation: serial=%d err=%v", serial, err)
		}
	}
	stopPublishing()
	if err := publish("b"); err != nil {
		t.Fatal(err)
	}
	if err := s.reload(); err != nil {
		t.Fatalf("stable generation did not reload: %v", err)
	}
	if serial, err := handshakeServing(t, s, "control.test", f.trust); err != nil || serial != 52 {
		t.Fatalf("stable generation did not activate: serial=%d err=%v", serial, err)
	}
}

func TestServingFileBoundsAndUnsafeModes(t *testing.T) {
	f := newServingFixture(t)
	dir := t.TempDir()
	c, k := f.pair(t, 61, "control.test", x509.ExtKeyUsageServerAuth)
	o := servingOptions(dir, f.trust)
	for _, tc := range []struct {
		name      string
		cert, key []byte
	}{{"public size", make([]byte, (1<<20)+1), k}, {"key size", c, make([]byte, (64<<10)+1)}} {
		t.Run(tc.name, func(t *testing.T) {
			writeServingPair(t, dir, tc.cert, tc.key)
			if s, e := NewServingFileSource(o); e == nil {
				s.Stop()
				t.Fatal("unbounded pair")
			}
		})
	}
	if runtime.GOOS == "windows" {
		return
	}
	writeServingPair(t, dir, c, k)
	if e := os.Chmod(dir, 0777); e != nil {
		t.Fatal(e)
	}
	defer func() { _ = os.Chmod(dir, 0700) }()
	if s, e := NewServingFileSource(o); e == nil {
		s.Stop()
		t.Fatal("writable PEM root accepted")
	}
}

func TestServingFileSourceSharedSANAtomicRotation(t *testing.T) {
	f := newServingFixture(t)
	dir := t.TempDir()
	names := []string{"one.test", "two.test"}
	cert, key := f.pairNames(t, 81, []string{"one.test", "two.test", "other.test"}, x509.ExtKeyUsageServerAuth)
	writeServingPair(t, dir, cert, key)
	o := servingOptions(dir, f.trust)
	o.ServerName = ""
	o.ServerNames = names
	s := mustServe(t, o)
	names[1] = "changed-by-caller.test"
	assertSerial := func(name string, want int64) {
		t.Helper()
		if n, e := handshakeServing(t, s, name, f.trust); e != nil || n != want {
			t.Fatalf("TLS %s: serial=%d err=%v", name, n, e)
		}
	}
	for _, name := range []string{"one.test", "two.test"} {
		if !s.ReadyFor(name) || !s.Ready() {
			t.Fatal("shared SAN not ready")
		}
		assertSerial(name, 81)
	}
	if s.ReadyFor("other.test") {
		t.Fatal("unmapped SAN ready")
	}
	if _, e := handshakeServing(t, s, "other.test", f.trust); e == nil {
		t.Fatal("unmapped SAN handshake succeeded")
	}
	// An otherwise-valid replacement missing one mapped SAN must not be
	// adopted by either host. Both remain on the exact same last-good pair.
	cert, key = f.pair(t, 82, "one.test", x509.ExtKeyUsageServerAuth)
	writeServingPair(t, dir, cert, key)
	if e := s.reload(); e == nil {
		t.Fatal("accepted a partial shared SAN candidate")
	}
	assertSerial("one.test", 81)
	assertSerial("two.test", 81)
	cert, key = f.pairNames(t, 83, []string{"one.test", "two.test"}, x509.ExtKeyUsageServerAuth)
	writeServingPair(t, dir, cert, key)
	if e := s.reload(); e != nil {
		t.Fatal(e)
	}
	assertSerial("one.test", 83)
	assertSerial("two.test", 83)
	s.now = func() time.Time { return f.inter.NotAfter }
	if s.Ready() || s.ReadyFor("one.test") || s.ReadyFor("two.test") {
		t.Fatal("expired verified path remained ready")
	}
}

func TestServingFileSourceNilAndCanceledContext(t *testing.T) {
	f := newServingFixture(t)
	dir := t.TempDir()
	c, k := f.pair(t, 91, "control.test", x509.ExtKeyUsageServerAuth)
	writeServingPair(t, dir, c, k)
	o := servingOptions(dir, f.trust)
	o.Interval = time.Hour

	//nolint:staticcheck // intentionally testing nil context safety
	s, err := OpenServingFileSource(nil, o)
	if err != nil {
		t.Fatalf("OpenServingFileSource(nil): %v", err)
	}
	s.Stop()

	s2 := mustServe(t, o)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	s2.Start(canceled)
	if s2.done != nil || s2.cancel != nil {
		s2.Stop()
		t.Fatal("Start with canceled context spawned background goroutine")
	}
	s2.Stop()

	//nolint:staticcheck // intentionally testing nil context safety
	if err := ProbeServing(nil, "not-an-addr", "control.test", f.trust, nil, time.Second); err == nil {
		t.Fatal("expected invalid probe error with nil ctx")
	}
}

// Strict PEM inspection and the pair returned for the wire must agree, even
// when a PEM bundle contains surrounding whitespace between its blocks.
func TestPEMChainMatchesWireChain(t *testing.T) {
	f := newServingFixture(t)
	raw, key := f.pair(t, 95, "control.test", x509.ExtKeyUsageServerAuth)
	raw = bytes.Replace(raw, []byte("\n-----BEGIN"), []byte("\n  -----BEGIN"), 1)
	parsed, err := ParseCertificatePEM(raw)
	if err != nil || len(parsed) != 2 {
		t.Fatalf("inspect chain: count=%d err=%v", len(parsed), err)
	}
	pair, err := ParseKeyPairStrict(raw, key)
	if err != nil {
		t.Fatal(err)
	}
	if len(pair.Certificate) != len(parsed) || !bytes.Equal(pair.Leaf.Raw, pair.Certificate[0]) {
		t.Fatalf("wire chain length %d; expected %d with consistent leaf", len(pair.Certificate), len(parsed))
	}
	for i, cert := range parsed {
		if !bytes.Equal(cert.Raw, pair.Certificate[i]) {
			t.Fatalf("wire certificate %d differs from inspected certificate", i)
		}
	}
}

// An IP-literal TLS client omits SNI. Such a name is supported only as a
// single origin: do not report readiness for a multi-name mapping we can't serve.
func TestServingFileRejectsAmbiguousIPMapping(t *testing.T) {
	f := newServingFixture(t)
	for _, names := range [][]string{{"control.test", "127.0.0.1"}, {"127.0.0.1", "::1"}} {
		dir := t.TempDir()
		c, k := f.pairNames(t, 96, names, x509.ExtKeyUsageServerAuth)
		writeServingPair(t, dir, c, k)
		o := servingOptions(dir, f.trust)
		o.ServerName, o.ServerNames = "", names
		if s, err := NewServingFileSource(o); err == nil {
			s.Stop()
			t.Errorf("accepted ambiguous mapping %v", names)
		}
	}
}
