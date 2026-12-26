package tlsstore

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// loopbackServing uses a real TCP listener, not only a callback or net.Pipe.
func loopbackServing(t *testing.T, s *ServingFileSource, roots *x509.CertPool) (string, func() (int64, error)) {
	t.Helper()
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, e := ln.Accept()
			if e != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			server := tls.Server(conn, &tls.Config{GetCertificate: s.GetCertificate, MinVersion: tls.VersionTLS12, SessionTicketsDisabled: true})
			_ = server.Handshake()
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); <-done })
	addr := ln.Addr().String()
	return addr, func() (int64, error) {
		cl, e := tls.DialWithDialer(&net.Dialer{Timeout: time.Second}, "tcp", addr, &tls.Config{ServerName: "control.test", RootCAs: roots, MinVersion: tls.VersionTLS12})
		if e != nil {
			return 0, e
		}
		defer func() { _ = cl.Close() }()
		return cl.ConnectionState().PeerCertificates[0].SerialNumber.Int64(), nil
	}
}

func requireServingSerial(t *testing.T, handshake func() (int64, error), want int64) {
	t.Helper()
	got, e := handshake()
	if e != nil || got != want {
		t.Fatalf("fresh TLS handshake serial=%d err=%v want=%d", got, e, want)
	}
}

func awaitServingSerial(t *testing.T, handshake func() (int64, error), want int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		got, e := handshake()
		if e == nil && got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("reload timeout serial=%d err=%v want=%d", got, e, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestOpenServingFileSourceDefaultAndMismatchedRotation(t *testing.T) {
	f := newServingFixture(t)
	dir := t.TempDir()
	c1, k1 := f.pair(t, 51, "control.test", x509.ExtKeyUsageServerAuth)
	c2, k2 := f.pair(t, 52, "control.test", x509.ExtKeyUsageServerAuth)
	writeServingPair(t, dir, c1, k1)
	o := servingOptions(dir, f.trust)
	basic, e := NewFileWatcher(FileWatcherOptions{CertPath: o.CertPath, KeyPath: o.KeyPath})
	if e != nil || basic.opts.Interval != 10*time.Minute {
		t.Fatalf("manual watcher should use the common 10min default: %v", e)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Default starts a real watcher with a 10min interval.
	defaultSource, e := OpenServingFileSource(ctx, o)
	if e != nil {
		t.Fatal(e)
	}
	if defaultSource.opts.Interval != 10*time.Minute || defaultSource.cancel == nil {
		t.Fatal("default watcher not started")
	}
	defaultSource.Stop()
	o.Interval = 10 * time.Millisecond
	failures := make(chan error, 8)
	o.OnError = func(e error) {
		select {
		case failures <- e:
		default:
		}
	}
	source, e := OpenServingFileSource(ctx, o)
	if e != nil {
		t.Fatal(e)
	}
	defer source.Stop()
	addr, handshake := loopbackServing(t, source, f.trust)
	requireServingSerial(t, handshake, 51)
	p1, err := ParseKeyPairStrict(c1, k1)
	if err != nil {
		t.Fatal(err)
	}
	if err := ProbeServing(ctx, addr, "control.test", f.trust, p1.Certificate, time.Second); err != nil {
		t.Fatalf("ProbeServing matched chain: %v", err)
	}
	p2, err := ParseKeyPairStrict(c2, k2)
	if err != nil {
		t.Fatal(err)
	}
	if err := ProbeServing(ctx, addr, "control.test", f.trust, p2.Certificate, time.Second); err == nil {
		t.Fatal("ProbeServing accepted mismatched chain")
	}
	// Individual file writes need not be atomic as a pair. A mismatched
	// candidate is never served, even while one file is valid alone.
	if e = os.WriteFile(o.CertPath, c2, 0644); e != nil {
		t.Fatal(e)
	}
	select {
	case <-failures:
	case <-time.After(2 * time.Second):
		t.Fatal("mismatched candidate not observed")
	}
	requireServingSerial(t, handshake, 51)
	if e = os.WriteFile(o.KeyPath, k2, 0600); e != nil {
		t.Fatal(e)
	}
	awaitServingSerial(t, handshake, 52)
	if e = os.WriteFile(o.CertPath, []byte("invalid"), 0644); e != nil {
		t.Fatal(e)
	}
	select {
	case <-failures:
	case <-time.After(2 * time.Second):
		t.Fatal("bad candidate not observed")
	}
	requireServingSerial(t, handshake, 52)
	cancel()
	source.Stop()
	if _, e = handshake(); e == nil || source.Ready() {
		t.Fatal("closed source still serves")
	}
}

func TestOpenServingFileSourceVersionedAndDisabled(t *testing.T) {
	t.Run("publication_gap", func(t *testing.T) {
		testOpenServingVersioned(t, false)
	})
	t.Run("atomic_replacement", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("atomic directory symlink replacement is unsupported")
		}
		testOpenServingVersioned(t, true)
	})
}

func testOpenServingVersioned(t *testing.T, atomicReplace bool) {
	t.Helper()
	f := newServingFixture(t)
	root := t.TempDir()
	c1, k1 := f.pair(t, 61, "control.test", x509.ExtKeyUsageServerAuth)
	c2, k2 := f.pair(t, 62, "control.test", x509.ExtKeyUsageServerAuth)
	writeServingPair(t, filepath.Join(root, "v1"), c1, k1)
	writeServingPair(t, filepath.Join(root, "v2"), c2, k2)
	if e := os.Symlink("v1", filepath.Join(root, "current")); e != nil {
		t.Skipf("symlink unavailable: %v", e)
	}
	o := servingOptions(filepath.Join(root, "current"), f.trust)
	o.RootDir = root
	o.Interval = 10 * time.Millisecond
	failures := make(chan error, 1)
	o.OnError = func(err error) {
		select {
		case failures <- err:
		default:
		}
	}
	auto, e := OpenServingFileSource(t.Context(), o)
	if e != nil {
		t.Fatal(e)
	}
	defer auto.Stop()
	o.DisableReload = true
	static, e := OpenServingFileSource(t.Context(), o)
	if e != nil {
		t.Fatal(e)
	}
	defer static.Stop()
	static.Start(t.Context())
	if static.cancel != nil || static.done != nil {
		t.Fatal("disabled reload starts worker")
	}
	_, active := loopbackServing(t, auto, f.trust)
	_, disabled := loopbackServing(t, static, f.trust)
	requireServingSerial(t, active, 61)
	requireServingSerial(t, disabled, 61)
	if e = os.Symlink("v2", filepath.Join(root, ".next")); e != nil {
		t.Fatal(e)
	}
	// Exercise a real publication gap on all platforms (including Windows,
	// where os.Rename cannot replace a directory symlink). The serving pair
	// must stay usable while current is absent, then rotate when it returns.
	current := filepath.Join(root, "current")
	if !atomicReplace {
		if e = os.Remove(current); e != nil {
			t.Fatal(e)
		}
		select {
		case err := <-failures:
			if !errors.Is(err, errOpenServingGeneration) {
				t.Fatalf("unexpected publication gap error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("publication gap not observed")
		}
		requireServingSerial(t, active, 61)
		requireServingSerial(t, disabled, 61)
	}
	if e = os.Rename(filepath.Join(root, ".next"), current); e != nil {
		t.Fatal(e)
	}
	awaitServingSerial(t, active, 62)
	requireServingSerial(t, disabled, 61)
}
