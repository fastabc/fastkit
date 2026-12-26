package tlsstore

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fastabc/fastkit/fsx"
)

// Check a real bounded file read, not just the slot in isolation. Both
// rotations deliberately preserve size and mtime including the private key.
func TestFileWatcherSameMetadataAndRecovery(t *testing.T) {
	f, dir := newServingFixture(t), t.TempDir()
	c1, k1 := f.pair(t, 10, "control.test", x509.ExtKeyUsageServerAuth)
	c2, k2 := f.pair(t, 11, "control.test", x509.ExtKeyUsageServerAuth)
	if len(c1) != len(c2) || len(k1) != len(k2) {
		t.Fatal("fixture lengths differ")
	}
	o := servingOptions(dir, f.trust)
	write := func(cert, key []byte) {
		t.Helper()
		writeServingPair(t, dir, cert, key)
		for _, path := range []string{o.CertPath, o.KeyPath} {
			if err := os.Chtimes(path, f.now, f.now); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(c1, k1)
	var reloaded, failed int
	w, err := NewFileWatcher(FileWatcherOptions{CertPath: o.CertPath, KeyPath: o.KeyPath, SlotOpts: SlotOptions{StrictVerify: true, ExpectedDNSNames: []string{"control.test"}}, OnError: func(error) { failed++ }, OnReload: func(*tls.Certificate) { reloaded++ }})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name            string
		cert, key       []byte
		serial          int64
		reloads, errors int
	}{
		{"half write", c2, k1, 10, 0, 1}, {"rotate", c2, k2, 11, 1, 1}, {"unchanged", c2, k2, 11, 1, 1}, {"corrupt", []byte("incomplete"), k2, 11, 1, 2}, {"repair", c1, k1, 10, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(tc.cert, tc.key)
			w.reloadIfChanged()
			got := w.Slot().Load()
			if got == nil || got.Leaf.SerialNumber.Int64() != tc.serial || reloaded != tc.reloads || failed != tc.errors {
				t.Fatalf("want serial %d & %d reloads, %d errors; got reloads=%d errors=%d", tc.serial, tc.reloads, tc.errors, reloaded, failed)
			}
		})
	}
}

func TestFileWatcherPollingGeneration(t *testing.T) {
	f, dir := newServingFixture(t), t.TempDir()
	c1, k1 := f.pair(t, 20, "control.test", x509.ExtKeyUsageServerAuth)
	c2, k2 := f.pair(t, 21, "control.test", x509.ExtKeyUsageServerAuth)
	c3, k3 := f.pair(t, 22, "control.test", x509.ExtKeyUsageServerAuth)
	p2, err := tls.X509KeyPair(c2, k2)
	if err != nil {
		t.Fatal(err)
	}
	writeServingPair(t, dir, c1, k1)
	o := servingOptions(dir, f.trust)
	synctest.Test(t, func(t *testing.T) {
		var errors int
		release := make(chan struct{})
		w, err := NewFileWatcher(FileWatcherOptions{CertPath: o.CertPath, KeyPath: o.KeyPath, Interval: time.Second, OnError: func(error) { errors++; <-release }})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		writeServingPair(t, dir, []byte("pending"), k1)
		w.Start(ctx)
		time.Sleep(time.Second)
		synctest.Wait()
		if errors != 1 {
			t.Fatalf("wanted blocked callback, got %d", errors)
		}
		a, b := make(chan struct{}), make(chan struct{})
		go func() { w.Stop(); close(a) }()
		go func() { w.Stop(); close(b) }()
		synctest.Wait()
		w.Start(ctx) // Must not create a new generation during the old callbacks.
		writeServingPair(t, dir, c2, k2)
		close(release)
		synctest.Wait()
		for _, ch := range []chan struct{}{a, b} {
			select {
			case <-ch:
			default:
				t.Fatal("Stop waited for a later generation")
			}
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := w.Slot().Load(); got == nil || got.Leaf.SerialNumber.Int64() != 20 {
			t.Fatal("overlapping Start installed a certificate")
		}
		w.Start(ctx)
		time.Sleep(time.Second)
		synctest.Wait()
		if got := w.Slot().Load(); got == nil || !bytes.Equal(got.Certificate[0], p2.Certificate[0]) {
			t.Fatal("explicit restart did not adopt the new leaf")
		}
		cancel()
		synctest.Wait()
		w.Start(t.Context()) // A naturally exited generation is restartable too.
		writeServingPair(t, dir, c1, k1)
		time.Sleep(time.Second)
		synctest.Wait()
		slot := w.TakeManagedSlot()
		if got := slot.Load(); got == nil || got.Leaf.SerialNumber.Int64() != 20 {
			t.Fatal("canceled generation could not restart")
		}
		if _, err := slot.SwapVerified(&p2); err != nil {
			t.Fatal(err)
		}
		writeServingPair(t, dir, c3, k3) // Not the already observed file generation.
		w.Start(t.Context())
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if !bytes.Equal(slot.Load().Certificate[0], p2.Certificate[0]) {
			t.Fatal("watcher wrote after handoff")
		}
		w.Stop()
	})
}

func TestFileWatcherNilContextStart(t *testing.T) {
	f := newServingFixture(t)
	dir := t.TempDir()
	c, k := f.pair(t, 31, "watch-nil.test", x509.ExtKeyUsageServerAuth)
	writeServingPair(t, dir, c, k)
	w, err := NewFileWatcher(FileWatcherOptions{
		CertPath: filepath.Join(dir, "cert.pem"),
		KeyPath:  filepath.Join(dir, "key.pem"),
		Interval: time.Hour,
	})
	if err != nil {
		t.Fatalf("NewFileWatcher: %v", err)
	}
	//nolint:staticcheck // intentionally testing nil context safety
	w.Start(nil)
	w.Stop()
}

func TestFileWatcherConfiguredRootReplacement(t *testing.T) {
	f := newServingFixture(t)
	dir := filepath.Join(t.TempDir(), "generation-root")
	cert, key := f.pair(t, 97, "control.test", x509.ExtKeyUsageServerAuth)
	writeServingPair(t, dir, cert, key)
	roots, err := fsx.NewRoots([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	opts := FileWatcherOptions{CertPath: filepath.Join(dir, "cert.pem"), KeyPath: filepath.Join(dir, "key.pem"), Roots: &roots}
	w, err := NewFileWatcher(opts)
	if err != nil {
		t.Fatal(err)
	}
	// A re-provisioned directory is a new operator root, even if its
	// name and file contents are unchanged. Recreate Roots to opt in.
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	writeServingPair(t, dir, cert, key)
	if err := w.reload(); err == nil {
		t.Fatal("accepted a replaced configured root")
	}
	if got := w.Slot().Load(); got == nil || got.Leaf.SerialNumber.Int64() != 97 {
		t.Fatal("rejected reread lost last-good")
	}
	freshRoots, err := fsx.NewRoots([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	opts.Roots = &freshRoots
	reopened, err := NewFileWatcher(opts)
	if err != nil || reopened.Slot().Load() == nil {
		t.Fatalf("explicit re-registration failed: %v", err)
	}
	opts.Interval = -time.Second
	if _, err := NewFileWatcher(opts); err == nil {
		t.Fatal("negative polling interval accepted")
	}
}
