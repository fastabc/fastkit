package consumer

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fastabc/fastkit/automem"
	"github.com/fastabc/fastkit/buildinfo"
	"github.com/fastabc/fastkit/cryptox"
	"github.com/fastabc/fastkit/fsx"
	"github.com/fastabc/fastkit/httpx"
	"github.com/fastabc/fastkit/httpx/spa"
	"github.com/fastabc/fastkit/jsonx"
	"github.com/fastabc/fastkit/lifecycle"
	"github.com/fastabc/fastkit/netx"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/encrypted"
	"github.com/fastabc/fastkit/objstore/file"
	"github.com/fastabc/fastkit/observe"
	"github.com/fastabc/fastkit/observe/prom"
	"github.com/fastabc/fastkit/observe/trace"
	"github.com/fastabc/fastkit/systemd"
	"github.com/fastabc/fastkit/systemd/daemon"
	"github.com/fastabc/fastkit/tlsstore"
	"github.com/fastabc/fastkit/wal"
)

func TestStrictConfigurationConsumer(t *testing.T) {
	dir := t.TempDir()
	check(t, os.Chmod(dir, 0700))
	file := filepath.Join(dir, "settings.json")
	check(t, os.WriteFile(file, []byte(`{"server":"https://service.example.test","listen":"127.0.0.1:8089"}`), 0600))
	raw, err := fsx.ReadProtectedFile(file, fsx.ReadPolicy{
		MaxBytes: 4096, Permissions: fsx.OwnerOnly, RequireNonEmpty: true,
	})
	check(t, err)
	type config struct {
		Server string `json:"server"`
		Listen string `json:"listen"`
	}
	var cfg config
	opt := jsonx.StrictObject(16)
	check(t, jsonx.DecodeBytes(raw, 4096, &cfg, opt))
	if err := jsonx.DecodeOne(strings.NewReader(`{"server":"one","ſerver":"two"}`), 4096, &config{}, opt); err == nil {
		t.Fatal("accepted Unicode-equivalent duplicate struct field")
	}
	origin, err := httpx.ParseOrigin(cfg.Server, httpx.OriginOptions{
		HTTPSOnly: true, Authority: netx.AuthorityOptions{RequireCanonical: true},
	})
	check(t, err)
	if origin.Canonical != cfg.Server || origin.Authority.Port != 443 {
		t.Fatal("unexpected parsed origin")
	}
	if _, err := httpx.ParseOrigin(cfg.Server+"/path", httpx.OriginOptions{HTTPSOnly: true}); err == nil {
		t.Fatal("non-origin URL accepted")
	}
	addr, err := netx.ParseExplicitBind(cfg.Listen)
	check(t, err)
	if !addr.Addr().IsLoopback() || addr.Port() != 8089 {
		t.Fatal("unexpected bind")
	}
	rawToken, err := cryptox.RandomBase64URL(32)
	check(t, err)
	token, err := base64.RawURLEncoding.DecodeString(rawToken)
	check(t, err)
	if len(token) != 32 {
		t.Fatal("unexpected random token byte size")
	}
	delay, err := httpx.ParseRetryAfter("30", time.Unix(0, 0))
	check(t, err)
	if delay != 30*time.Second {
		t.Fatal("retry delay changed")
	}
}

func TestVersionedDirectoryConsumer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("native filesystem ACL/symlink/directory-sync qualification is separate")
	}
	dir := t.TempDir()
	check(t, os.Chmod(dir, 0700))
	check(t, os.Mkdir(filepath.Join(dir, "versions"), 0700))
	root, err := os.OpenRoot(dir)
	check(t, err)
	defer root.Close()
	lock, err := fsx.AcquireDirLockAt(root)
	check(t, err)
	defer lock.Release()
	files := []fsx.StagedFileSpec{{Name: "config", Data: []byte("local fixture"), Perm: 0600}}
	err = fsx.StageDir(root, "versions/v1", files)
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip("directory sync unsupported")
	}
	check(t, err)
	// Identical replay must not replace the immutable target.
	check(t, fsx.StageDir(root, "versions/v1", files))
	result, err := fsx.PromoteLink(root, "current", "versions/v1", "")
	check(t, err)
	if !result.Renamed || !result.Durable {
		t.Fatal("promotion not durably committed")
	}
	target, err := root.Readlink("current")
	check(t, err)
	if target != "versions/v1" {
		t.Fatal("unexpected active generation")
	}
	generation, err := root.OpenRoot(target)
	check(t, err)
	defer generation.Close()
	raw, err := fsx.ReadRegularAt(generation, "config", fsx.ReadPolicy{MaxBytes: 1024, Permissions: fsx.OwnerOnly})
	check(t, err)
	if string(raw) != "local fixture" {
		t.Fatal("wrong generation")
	}
	if _, err := fsx.PromoteLink(root, "current", "versions/v1", ""); !errors.Is(err, fsx.ErrLinkConflict) {
		t.Fatal("stale active selection was not rejected")
	}
}

func TestBoundedAssetConsumer(t *testing.T) {
	var compressed bytes.Buffer
	z := gzip.NewWriter(&compressed)
	_, err := z.Write([]byte("local fixture"))
	check(t, err)
	check(t, z.Close())
	dist := fstest.MapFS{
		"index.html":       {Data: []byte("<html>local fixture</html>")},
		"assets/app.js.gz": {Data: compressed.Bytes()},
	}
	limits := spa.AssetLimits{MaxFiles: 8, MaxBytes: 1024,
		MaxFileBytes: 512, MaxDecompressedBytes: 1024,
		MaxIndexBytes: 128, MaxIndexCacheBytes: 256}
	h, err := spa.NewHandler(dist, spa.Options{
		BasePath: "/", APIPrefixes: []string{"/api"},
		Precompressed: true, EnableETag: true, Limits: limits,
	})
	check(t, err)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "local fixture" {
		t.Fatal("valid asset was not served as identity")
	}
	limits.MaxDecompressedBytes = 2
	if _, err := spa.NewHandler(dist, spa.Options{Precompressed: true, Limits: limits}); err == nil {
		t.Fatal("over-budget compressed distribution accepted")
	}
}

func TestWALAndEncryptedObjectStoreConsumer(t *testing.T) {
	ctx := t.Context()
	log, err := wal.Open(filepath.Join(t.TempDir(), "wal"), wal.Options{SyncMode: wal.SyncNone})
	check(t, err)
	defer log.Close()
	seq, err := log.Append(ctx, []byte("delta-1"), 0, 1)
	check(t, err)
	if seq != 1 {
		t.Fatalf("unexpected WAL seq %d", seq)
	}
	check(t, log.Rotate())
	if removed, err := log.TruncateBefore(2); err != nil || removed != 1 {
		t.Fatalf("TruncateBefore after Rotate = (%d, %v)", removed, err)
	}

	raw, err := file.Open(filepath.Join(t.TempDir(), "store"), file.Options{})
	check(t, err)
	defer raw.Close()

	var master [32]byte
	for i := range master {
		master[i] = byte(i + 1)
	}
	ring, err := cryptox.NewStaticKeyRing("k1", map[string][32]byte{"k1": master})
	check(t, err)
	defer ring.Close()
	derived, err := cryptox.NewDomainKeyRing(ring, "consumer", "secret-v1")
	check(t, err)

	enc, err := encrypted.Wrap(raw, encrypted.Policy{
		Scope:      "spiffe://consumer.local/prod:1",
		ProtectAll: true,
		Keys:       derived,
	})
	check(t, err)
	if _, ok := objstore.LeaseStoreOf(enc); !ok {
		t.Fatal("LeaseStoreOf(enc) returned false")
	}
	key := objstore.Key{Scope: "default", Kind: "secret", Name: "tls"}
	_, err = enc.Create(ctx, objstore.Object{Key: key, Data: []byte("private-key-material")})
	check(t, err)
	got, err := enc.Get(ctx, key)
	check(t, err)
	if string(got.Data) != "private-key-material" {
		t.Fatalf("unexpected decrypted payload: %q", string(got.Data))
	}
	stored, err := raw.Get(ctx, key)
	check(t, err)
	if bytes.Contains(stored.Data, []byte("private-key-material")) {
		t.Fatal("plaintext leaked into raw file store")
	}
	if !objstore.SupportsResumeWatch(enc) {
		t.Fatal("SupportsResumeWatch(enc) returned false")
	}
	rep, err := enc.RekeyWithReport(ctx, objstore.Range{Kind: "secret"}, encrypted.RekeyOptions{})
	check(t, err)
	if rep.Scanned != 1 || rep.Rekeyed != 0 {
		t.Fatalf("unexpected RekeyWithReport: %+v", rep)
	}
	check(t, enc.Close())

	// Exercise v0.3.0 & v0.3.1 public APIs: fsx.OpenPrivateRoot/OwnerPolicy,
	// cryptox.ReadKey32File/DecodeKey32/CachedKeyRing, wal.HasSegments/ReplayReadOnly,
	// objstore.NewReadOnly/IsReadOnly/Follow, file.HasState/OpenReadOnly, Gate, TwoPhase.Close.
	privDir := filepath.Join(t.TempDir(), "priv")
	privRoot, _, err := fsx.OpenPrivateRoot(privDir, fsx.PrivateRootOptions{
		Create: true,
		Owner:  fsx.OwnerCurrentUser,
	})
	check(t, err)
	privInfo, err := privRoot.Stat(".")
	check(t, err)
	check(t, fsx.CheckOwner(privInfo, fsx.OwnerCurrentUser))
	check(t, privRoot.Close())

	keyPath := filepath.Join(privDir, "key32")
	check(t, os.WriteFile(keyPath, master[:], 0600))
	loadedKey, err := cryptox.ReadKey32File(keyPath)
	check(t, err)
	if loadedKey != master {
		t.Fatal("ReadKey32File mismatch")
	}

	hasState, err := file.HasStateWithOptions(raw.Dir(), file.ReadOnlyOptions{Owner: fsx.OwnerCurrentUser})
	check(t, err)
	if !hasState {
		t.Fatal("HasStateWithOptions returned false for live store")
	}
	roFile, err := file.OpenReadOnly(raw.Dir(), file.ReadOnlyOptions{Owner: fsx.OwnerCurrentUser})
	check(t, err)
	defer roFile.Close()
	if !objstore.IsReadOnly(roFile) {
		t.Fatal("IsReadOnly(file.OpenReadOnly) returned false")
	}
	if _, err := roFile.Put(ctx, objstore.Object{Key: key, Data: []byte("x")}); !errors.Is(err, objstore.ErrReadOnly) {
		t.Fatalf("roFile.Put = %v, want ErrReadOnly", err)
	}
	encRO, err := encrypted.Wrap(roFile, encrypted.Policy{
		Scope:      "spiffe://consumer.local/prod:1",
		ProtectAll: true,
		Keys:       derived,
	})
	check(t, err)
	gotRO, err := encRO.Get(ctx, key)
	check(t, err)
	if string(gotRO.Data) != "private-key-material" {
		t.Fatalf("encRO.Get = %q", gotRO.Data)
	}
	if _, err := wal.HasSegments(filepath.Join(raw.Dir(), "wal"), wal.ReadOnlyOptions{Owner: fsx.OwnerCurrentUser}); err != nil {
		t.Fatalf("wal.HasSegments: %v", err)
	}
	followCtx, cancelFollow := context.WithCancel(ctx)
	if err := objstore.Follow(followCtx, objstore.NewReadOnly(enc), objstore.FollowOptions{
		Ranges: []objstore.Range{{Kind: "secret"}},
		OnReset: func(_ context.Context, _ objstore.View) error {
			cancelFollow()
			return nil
		},
		OnBatch: func(_ context.Context, _ objstore.RevisionBatch) error { return nil },
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Follow = %v, want context.Canceled", err)
	}

	cached, err := cryptox.NewCachedKeyRing(derived, time.Minute)
	check(t, err)
	defer cached.Close()
	if _, _, err := cached.Active(ctx); err != nil {
		t.Fatalf("CachedKeyRing.Active: %v", err)
	}

	var decoded struct {
		A int `json:"a"`
	}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1,"a":2}`))
	if err := httpx.DecodeJSON(httptest.NewRecorder(), req, 1024, &decoded); !errors.Is(err, httpx.ErrInvalidJSON) {
		t.Fatalf("DecodeJSON duplicate key = %v, want ErrInvalidJSON", err)
	}

	gate := automem.NewGate(2, nil)
	check(t, gate.Admit())
	gate.Release()

	tp := lifecycle.NewTwoPhase[int](nil, nil, nil)
	v := 1
	tp.Publish(&v, time.Second)
	check(t, tp.Close(ctx))
}

func TestTLSStoreConsumer(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "consumer ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	check(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	check(t, err)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(t, err)
	leafTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "svc.example.test"},
		DNSNames:              []string{"svc.example.test"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(12 * time.Hour),
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	check(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	check(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	roots, err := tlsstore.ParseTrustRoots(caPEM)
	check(t, err)
	pair, err := tlsstore.ParseKeyPairStrict(certPEM, keyPEM)
	check(t, err)
	verified, err := tlsstore.VerifyPair(&pair, tlsstore.VerifyPolicy{
		ServerName:            "svc.example.test",
		TrustRoots:            roots,
		Now:                   now,
		RequirePresentedChain: true,
	})
	check(t, err)
	if verified.SHA256Fingerprint == "" {
		t.Fatal("empty leaf fingerprint")
	}

	slot, err := tlsstore.NewSlot(&pair, tlsstore.SlotOptions{StrictVerify: true, TrustRoots: roots})
	check(t, err)
	store := tlsstore.NewStore()
	store.Replace([]tlsstore.Entry{{DNSNames: []string{"svc.example.test"}, Slot: slot}}, nil)
	got, err := store.GetCertificate(&tls.ClientHelloInfo{ServerName: "svc.example.test"})
	check(t, err)
	if got == nil {
		t.Fatal("missing certificate from tlsstore.Store")
	}

	dir := t.TempDir()
	check(t, os.Chmod(dir, 0700))
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	check(t, os.WriteFile(certPath, certPEM, 0644))
	check(t, os.WriteFile(keyPath, keyPEM, 0600))
	src, err := tlsstore.OpenServingFileSource(t.Context(), tlsstore.ServingFileOptions{
		CertPath:      certPath,
		KeyPath:       keyPath,
		ServerName:    "svc.example.test",
		TrustRoots:    roots,
		Owner:         fsx.OwnerCurrentUser,
		DisableReload: true,
	})
	check(t, err)
	defer src.Stop()
	if !src.Ready() {
		t.Fatal("ServingFileSource not ready")
	}
	anySrc, err := tlsstore.OpenServingFileSource(t.Context(), tlsstore.ServingFileOptions{
		CertPath:           certPath,
		KeyPath:            keyPath,
		AllowAnyServerName: true,
		TrustRoots:         roots,
		Owner:              fsx.OwnerCurrentUser,
		DisableReload:      true,
	})
	check(t, err)
	defer anySrc.Stop()
	if !anySrc.Ready() {
		t.Fatal("AllowAnyServerName ServingFileSource not ready")
	}

	var tk [32]byte
	for i := range tk {
		tk[i] = byte(i + 1)
	}
	tkSrc, err := tlsstore.NewContextTicketKeySource(t.Context(), func(context.Context) ([]byte, error) {
		return bytes.Clone(tk[:]), nil
	})
	check(t, err)
	check(t, tkSrc.Reload(t.Context()))
	if rawKeys := tlsstore.TicketKeysAsBytes(tkSrc.Load()); len(rawKeys) != 1 || rawKeys[0] != tk {
		t.Fatal("ticket key round-trip mismatch")
	}

	wrapped := tlsstore.InstallACMEHandshake(&tls.Config{GetCertificate: store.GetCertificate}, func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		return &pair, nil
	})
	chalCfg, err := wrapped.GetConfigForClient(&tls.ClientHelloInfo{
		ServerName:      "svc.example.test",
		SupportedProtos: []string{tlsstore.ACMEALPNProtocol},
	})
	check(t, err)
	if chalCfg == nil || chalCfg.ClientAuth != tls.NoClientCert {
		t.Fatalf("unexpected ACME challenge config: %+v", chalCfg)
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestObserveScrape(t *testing.T) {
	r := observe.NewRegistry()
	counter, err := r.Counter("fixture_total", "Fixture count.", observe.Label{Name: "result", Value: "ok"})
	if err != nil {
		t.Fatal(err)
	}
	counter.Inc()
	w := httptest.NewRecorder()
	prom.Handler(r).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "fixture_total{result=\"ok\"} 1\n") {
		t.Fatalf("unexpected scrape: %d %q", w.Code, w.Body.String())
	}
}

func TestHostProvisioningConsumer(t *testing.T) {
	info := buildinfo.CollectComponents("v0.5.0", buildinfo.CollectOptions{
		Components: []buildinfo.ComponentSpec{{Name: "kit", Module: "github.com/fastabc/fastkit"}},
	})
	if info.AppVersion != "v0.5.0" || len(info.Components) != 1 || info.Components[0].Name != "kit" {
		t.Fatalf("unexpected build manifest: %+v", info)
	}
	dir := t.TempDir()
	check(t, os.Chmod(dir, 0700))
	check(t, os.WriteFile(filepath.Join(dir, "active"), []byte("k1\n"), 0600))
	check(t, os.WriteFile(filepath.Join(dir, "k1.key"), bytes.Repeat([]byte{42}, 32), 0600))
	keys, err := cryptox.OpenOrInitFileKeyRing(dir, false)
	check(t, err)
	defer keys.Close()
	id, _, err := keys.Active(t.Context())
	check(t, err)
	if id != "k1" {
		t.Fatalf("unexpected active key id: %q", id)
	}
}

func TestServiceAndTraceConsumer(t *testing.T) {
	rendered, err := systemd.Render(systemd.ServiceSpec{Name: "example-dev.service", ExecStart: "/usr/bin/example"})
	check(t, err)
	if !strings.Contains(rendered, "ExecStart=/usr/bin/example") {
		t.Fatal("missing custom service command")
	}
	tc := trace.New()
	header := make(http.Header)
	tc.Inject(header)
	next, ok := trace.Extract(header)
	if !ok || next.TraceID() != tc.TraceID() || next.SpanID() != tc.SpanID() {
		t.Fatal("invalid trace propagation")
	}
	dir := t.TempDir()
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	name := "fixture"
	f := filepath.Join(dir, name)
	check(t, os.WriteFile(f, []byte("ok"), 0600))
	t.Setenv("FASTKIT_FIXTURE_CREDENTIAL", "env")
	selected, err := daemon.ReadCredentialOrEnv(name, "FASTKIT_FIXTURE_CREDENTIAL", 2)
	check(t, err)
	if selected != "ok" {
		t.Fatal("named credential must win over the environment")
	}
	data, err := daemon.ReadCredential(name, 2)
	check(t, err)
	if string(data) != "ok" {
		t.Fatal("credential did not round trip")
	}
	if _, err = daemon.ReadCredential(name, 1); err == nil {
		t.Fatal("credential size not enforced")
	}
	if runtime.GOOS != "windows" {
		check(t, os.Chmod(f, 0666))
		if _, err = daemon.ReadCredential(name, 2); err == nil {
			t.Fatal("credential permissions not enforced")
		}
	}
}
