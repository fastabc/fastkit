package geo

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

type updateTransport func(*http.Request) (*http.Response, error)

func (f updateTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func updateReply(code int, b []byte) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), ContentLength: int64(len(b)), Body: io.NopCloser(bytes.NewReader(b))}
}

func updateFixture(code string) []byte {
	return buildTestGeoIPDat(map[string][]netip.Prefix{code: {netip.MustParsePrefix("203.0.113.0/24")}})
}

func testURLProvider(t *testing.T, cfg ProviderConfig, rt updateTransport) *Provider {
	t.Helper()
	cfg.AllowMissingInitial = true
	cfg.DisableWatch = true
	cfg.Update = &UpdateConfig{Source: SourceURL, URLs: []string{"https://fixtures.invalid/geo.dat"}, HTTPClient: &http.Client{Transport: rt}}
	p, err := NewProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestZeroProviderRefresh(t *testing.T) {
	var p Provider
	if changed, err := p.Reload(t.Context()); changed || err != nil {
		t.Fatalf("zero Provider.Reload = (%v, %v)", changed, err)
	}
	if _, err := p.UpdateNow(t.Context()); err == nil {
		t.Fatal("unconfigured zero Provider updated")
	}
}

func TestRefreshWaitHonorsCancellation(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	p := testURLProvider(t, ProviderConfig{Path: filepath.Join(t.TempDir(), "geo.dat")}, func(req *http.Request) (*http.Response, error) {
		close(entered)
		select {
		case <-release:
			return updateReply(http.StatusOK, updateFixture("US")), nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})
	active := make(chan error, 1)
	go func() { _, err := p.UpdateNow(t.Context()); active <- err }()
	defer func() {
		close(release)
		if err := <-active; err != nil {
			t.Errorf("original update: %v", err)
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("original update did not reach transport")
	}
	for _, op := range []func(context.Context) error{
		func(ctx context.Context) error { _, err := p.Reload(ctx); return err },
		func(ctx context.Context) error { _, err := p.UpdateNow(ctx); return err },
	} {
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() { result <- op(ctx) }()
		cancel()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("queued refresh = %v, want canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("queued refresh waited for unrelated download after cancellation")
		}
	}
}

func TestUpdateValidatorsFollowInstalledArtifact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geo.dat")
	original := updateFixture("US")
	other := updateFixture("FR")
	var hits int
	replaceDuringRequest := false
	p := testURLProvider(t, ProviderConfig{Path: path}, func(req *http.Request) (*http.Response, error) {
		hits++
		if hits == 1 {
			return updateReply(304, nil), nil
		}
		if req.Header.Get("If-None-Match") != "" {
			if replaceDuringRequest {
				replaceDuringRequest = false
				tmp := path + ".new"
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(tmp, other, 0600); err != nil {
					t.Fatal(err)
				}
				// Same size and timestamp must not authorize a 304 for a
				// replacement that has a different file identity.
				if err := os.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(tmp, path); err != nil {
					t.Fatal(err)
				}
			}
			return updateReply(304, nil), nil
		}
		r := updateReply(200, original)
		r.Header.Set("ETag", `"v1"`)
		return r, nil
	})
	if res, err := p.UpdateNow(t.Context()); err == nil || res.NotModified || p.Status().Loaded {
		t.Fatal("unsolicited 304 accepted", res, err)
	}
	if _, err := p.UpdateNow(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := p.Status()
	if res, err := p.UpdateNow(t.Context()); err != nil || !res.NotModified {
		t.Fatal(res, err)
	}
	if st := p.Status(); !st.LastReload.Equal(before.LastReload) || st.LastUpdate.Before(before.LastUpdate) {
		t.Fatalf("304 changed reload timestamp: %v -> %v", before, st)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if res, err := p.UpdateNow(t.Context()); err != nil || res.NotModified {
		t.Fatal("did not restore removed file", res, err)
	}
	replaceDuringRequest = true
	if res, err := p.UpdateNow(t.Context()); err != nil || res.NotModified {
		t.Fatal("did not refresh replaced file", res, err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("incorrect committed bytes: %x %v", got, err)
	}
	if hits != 6 {
		t.Fatalf("requests = %d want 6", hits)
	}
}

func TestUpdateArchiveIntegrityAndBounds(t *testing.T) {
	orig := updateFixture("US")
	changed := updateFixture("FR")
	for _, tc := range []struct {
		name    string
		damage  func([]byte) []byte
		limit   int64
		wantErr error
	}{
		{"trailer", func(b []byte) []byte { return b[:len(b)-4] }, 8192, io.ErrUnexpectedEOF},
		{"crc", func(b []byte) []byte { b[len(b)-8] ^= 1; return b }, 8192, nil},
		{"expanded", func(b []byte) []byte { return b }, 1024, ErrSizeLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "geo.dat")
			if err := os.WriteFile(path, orig, 0600); err != nil {
				t.Fatal(err)
			}
			wire := tc.damage(tarGzBytes(t, "geo.dat", changed))
			p, err := NewProvider(ProviderConfig{Path: path, DisableWatch: true, Update: &UpdateConfig{Source: SourceURL, URLs: []string{"https://fixtures.invalid/db.tar.gz"}, MaxBytes: tc.limit,
				HTTPClient: &http.Client{Transport: updateTransport(func(*http.Request) (*http.Response, error) { return updateReply(200, wire), nil })}}})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = p.Close() }()
			first := p.Snapshot()
			if _, err = p.UpdateNow(t.Context()); err == nil || tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("unexpected update error: %v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, orig) || p.Snapshot() != first {
				t.Fatalf("LKG changed: %x %v", got, err)
			}
		})
	}
}

func TestUpdateLimitsAndRequestedCodes(t *testing.T) {
	fixture := updateFixture("US")
	rt := updateTransport(func(*http.Request) (*http.Response, error) { return updateReply(200, fixture), nil })
	// A fallback and an explicit higher Update.MaxBytes must both respect the configured cap.
	cap := int64(len(fixture) - 1)
	path := filepath.Join(t.TempDir(), "geo.dat")
	p, err := NewProvider(ProviderConfig{Path: path, AllowMissingInitial: true, MaxFileBytes: cap, Update: &UpdateConfig{
		Source: SourceURL, URLs: []string{"https://fixtures.invalid/initial.dat"}, MaxBytes: cap * 2, FallbackToLite: true, HTTPClient: &http.Client{Transport: rt},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	if _, err = p.UpdateNow(t.Context()); !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("Provider cap ignored: %v", err)
	}
	u := NewUpdater(&http.Client{Transport: rt})
	if _, err = u.UpdateGeoIPFile(t.Context(), path, cap, []string{"https://fixtures.invalid/initial.dat"}, true); !errors.Is(err, ErrSizeLimit) {
		t.Fatalf("streaming fallback cap ignored: %v", err)
	}
	if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected destination: %v", err)
	}
	if _, err = u.UpdateGeoIPFile(t.Context(), path, math.MaxInt64, []string{"https://fixtures.invalid/initial.dat"}, false); err != nil {
		t.Fatalf("max-int stream cap: %v", err)
	}
	codes := []string{"US"}
	filtered := testURLProvider(t, ProviderConfig{Path: path, WantedCodes: codes}, rt)
	codes[0] = "FR"
	if _, err = filtered.UpdateNow(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := filtered.LookupCountry(netip.MustParseAddr("203.0.113.10")); got != "US" {
		t.Fatalf("retained caller's mutable filter: %s", got)
	}
}

func TestProviderCloseStopsActiveRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geo.dat")
	started := make(chan struct{})
	p := testURLProvider(t, ProviderConfig{Path: path}, func(req *http.Request) (*http.Response, error) {
		close(started)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	done := make(chan error, 1)
	go func() { done <- p.Run(t.Context()) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("initial fetch never started")
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not stop after Close")
	}
	if _, err := p.UpdateNow(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("update after Close: %v", err)
	}
	if _, err := p.Reload(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("reload after Close: %v", err)
	}
}

func TestCustomDatURLNeverSwitchesPublisherOrRevision(t *testing.T) {
	for _, raw := range []string{
		"https://github.com/my-org/geo-data/releases/latest/download/geoip.dat",
		"https://cdn.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@v1.2.3/geosite-lite.dat",
		"https://mirror.invalid/my.dat?source=MetaCubeX/meta-rules-dat",
	} {
		if got := DetectDatEdition(raw); got != EditionCustom {
			t.Errorf("edition for %s = %s", raw, got)
		}
		for _, resolve := range []func(string) []string{ResolveGeoIPDatURLs, ResolveGeoSiteDatURLs} {
			if urls := resolve(raw); len(urls) != 1 || urls[0] != raw {
				t.Errorf("custom source expanded: %v", urls)
			}
		}
	}
}

func TestProbeRejectsMalformedMetadata(t *testing.T) {
	for _, tag := range []string{`"ffe1-part"`, `fff-bad`, `W/"12-"`, `W/"12-missingquote`} {
		if _, ok := ParseJSDelivrETagSize(tag); ok {
			t.Errorf("ordinary/malformed ETag used as byte count: %q", tag)
		}
	}
	c := &http.Client{Transport: updateTransport(func(*http.Request) (*http.Response, error) { return updateReply(304, []byte("x")), nil })}
	if _, _, err := ProbeURLSize(t.Context(), c, "https://fixtures.invalid/head"); err == nil {
		t.Fatal("unconditional HEAD 304 used as size response")
	}
}

func TestUpdateTelemetryOmitsSensitiveURL(t *testing.T) {
	const endpoint = "https://a-user:a-password@fixtures.invalid/a-token-path/file?signature=a-secret-value"
	transportErr := errors.New("transport unavailable for " + endpoint)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	p, err := NewProvider(ProviderConfig{Path: filepath.Join(t.TempDir(), "geo.dat"), AllowMissingInitial: true, DisableWatch: true, Logger: logger,
		Update: &UpdateConfig{Source: SourceURL, URLs: []string{endpoint}, HTTPClient: &http.Client{Transport: updateTransport(func(*http.Request) (*http.Response, error) { return nil, transportErr })}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	_, err = p.UpdateNow(t.Context())
	var urlErr *url.Error
	if !errors.Is(err, transportErr) || !errors.As(err, &urlErr) {
		t.Fatal(err)
	}
	assertSafe := func(label, msg string) {
		t.Helper()
		if !strings.Contains(msg, "fixtures.invalid") {
			t.Errorf("%s: source origin missing: %q", label, msg)
		}
		for _, s := range []string{"a-user", "a-password", "a-token-path", "a-secret-value"} {
			if strings.Contains(msg, s) {
				t.Errorf("%s: URL leaked %s", label, s)
			}
		}
	}
	assertSafe("update", err.Error())
	assertSafe("status", p.Status().LastError)
	if _, _, err := ProbeURLSize(t.Context(), p.updater.client, endpoint); err == nil {
		t.Fatal("missing probe error")
	} else {
		assertSafe("probe", err.Error())
	}

	// A response-body read error need not be a url.Error.
	p.updater.client = &http.Client{Transport: updateTransport(func(*http.Request) (*http.Response, error) {
		resp := updateReply(http.StatusOK, nil)
		resp.ContentLength = -1
		resp.Body = io.NopCloser(iotest.ErrReader(transportErr))
		return resp, nil
	})}
	if _, err = p.UpdateNow(t.Context()); !errors.Is(err, transportErr) {
		t.Fatalf("response body cause: %v", err)
	}
	assertSafe("response body", err.Error())
	assertSafe("response body status", p.Status().LastError)

	// Successful initial download logs the source; do not log its full signed URL.
	success := func(req *http.Request) (*http.Response, error) { return updateReply(200, updateFixture("US")), nil }
	p.updater.client = &http.Client{Transport: updateTransport(success)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(time.Millisecond)
	defer poll.Stop()
	for !p.Status().Loaded {
		select {
		case <-poll.C:
		case <-deadline.C:
			cancel()
			<-done
			t.Fatal("initial update did not finish")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertSafe("success log", logBuf.String())
}

func TestUpdateRestoresActiveSnapshotOnValid304(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geo.dat")
	hits := 0
	p := testURLProvider(t, ProviderConfig{Path: path}, func(req *http.Request) (*http.Response, error) {
		hits++
		if req.Header.Get("If-None-Match") == "v1" {
			return updateReply(304, nil), nil
		}
		r := updateReply(200, updateFixture("US"))
		r.Header.Set("ETag", "v1")
		return r, nil
	})
	if _, err := p.UpdateNow(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, updateFixture("FR"), 0600); err != nil {
		t.Fatal(err)
	}
	if changed, err := p.Reload(t.Context()); err != nil || !changed {
		t.Fatal(changed, err)
	}
	intermediate := p.snap.Load()
	addr := netip.MustParseAddr("203.0.113.1")
	if p.LookupCountry(addr) != "FR" {
		t.Fatal("wrong intermediate snapshot")
	}
	// Consecutive activations can have equal wall-clock timestamps, notably
	// on Windows. Seed a known past time so we can verify LastReload is
	// refreshed without requiring a clock tick or sleeping.
	previousReload := time.Unix(1, 0).UTC()
	p.stateMu.Lock()
	p.lastReload = previousReload
	p.stateMu.Unlock()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".old", path); err != nil {
		t.Fatal(err)
	}
	res, err := p.UpdateNow(t.Context())
	restored := p.snap.Load()
	activated := p.Status().LastReload
	if err != nil || !res.NotModified || hits != 2 || p.LookupCountry(addr) != "US" ||
		restored == intermediate || !activated.After(previousReload) {
		t.Fatalf("restore: %+v %v, hits=%d active=%s, same snapshot=%t, last reload=%v",
			res, err, hits, p.LookupCountry(addr), restored == intermediate, activated)
	}
	if res, err = p.UpdateNow(t.Context()); err != nil || !res.NotModified ||
		hits != 3 || p.snap.Load() != restored || !p.Status().LastReload.Equal(activated) {
		t.Fatal("ordinary 304 reloaded", res, err)
	}
}
