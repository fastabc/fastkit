package geo

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fastabc/fastkit/fsx"
	"github.com/fastabc/fastkit/iox"
	"github.com/fastabc/fastkit/netx/ssrf"
)

const (
	defaultRequestTimeout       = 2 * time.Minute
	maxLicenseKeyBytes          = 4096
	defaultStreamMaxBytes int64 = 64 << 20
)

// UpdateConfig configures Mode B scheduled GeoIP database downloads.
type UpdateConfig struct {
	Source         string
	URLs           []string
	AccountID      string
	LicenseKey     string
	LicenseKeyFile string
	Interval       time.Duration
	RequestTimeout time.Duration
	MaxBytes       int64
	FallbackToLite bool
	HTTPClient     *http.Client
	Now            func() time.Time
}

// UpdateResult summarizes a single database update attempt.
type UpdateResult struct {
	UsedURL        string // original configured URL; it may contain credentials, so do not log it verbatim
	SizeBytes      int64
	NotModified    bool
	FellBackToLite bool
	PrimaryErr     error
}

// Updater streams, validates, and atomically replaces GeoIP.dat / GeoSite.dat
// files with O(1) heap buffering (suitable for memory-constrained hosts).
// Pass a custom *http.Client (e.g. ssrf.NewHTTPClient with DialControl) to
// attach platform socket protection or custom proxy rules.
type Updater struct {
	Client *http.Client
}

// NewUpdater constructs a standalone streaming Updater. When client is nil,
// an SSRF-safe fail-closed client allowing up to 5 validated redirects is used.
func NewUpdater(client *http.Client) *Updater {
	if client == nil {
		client = defaultHTTPClient(defaultRequestTimeout)
	}
	return &Updater{Client: client}
}

func defaultHTTPClient(timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	return ssrf.NewHTTPClient(ssrf.Policy{
		MaxRedirects: 5,
		Timeout:      timeout,
	})
}

// sourceOrigin is safe for telemetry even for signed or user-supplied URLs.
func sourceOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "<source>"
	}
	return u.Scheme + "://" + u.Host
}

// Preserve the cause for errors.Is/As, but never format untrusted error text:
// transports, response-body readers and archive entries can echo signed URLs.
type sourceFailure struct {
	summary string
	cause   error
}

func (e sourceFailure) Error() string { return e.summary }
func (e sourceFailure) Unwrap() error { return e.cause }

type sourceHTTPStatus int

func (s sourceHTTPStatus) Error() string { return fmt.Sprintf("HTTP %d", s) }

var errUnconditional304 = errors.New("unexpected HTTP 304 for unconditional request")

func sourceError(op, raw string, err error) error {
	summary := op + " " + sourceOrigin(raw)
	var status sourceHTTPStatus
	if errors.As(err, &status) {
		summary += ": " + status.Error()
	} else {
		for _, known := range []error{context.Canceled, context.DeadlineExceeded, ErrSizeLimit, ErrUnsupportedFormat, errUnconditional304, errDatCorrupt, errMMDBCorrupt, io.ErrUnexpectedEOF} {
			if errors.Is(err, known) {
				summary += ": " + known.Error()
				break
			}
		}
	}
	return sourceFailure{summary: summary, cause: err}
}

// ParseJSDelivrETagSize decodes the exact byte length from jsDelivr weak ETags
// formatted as W/"<hexByteLength>-<hash>".
func ParseJSDelivrETagSize(etag string) (int64, bool) {
	s := strings.TrimSpace(etag)
	s, ok := strings.CutPrefix(s, `W/"`)
	if !ok {
		return 0, false
	}
	s, ok = strings.CutSuffix(s, `"`)
	if !ok {
		return 0, false
	}
	hexPart, digest, ok := strings.Cut(s, "-")
	if !ok || digest == "" || strings.ContainsAny(s, " \t\"") || strings.HasPrefix(hexPart, "+") || len(hexPart) == 0 || len(hexPart) > 12 {
		return 0, false
	}
	n, err := strconv.ParseInt(hexPart, 16, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// ProbeURLSize determines the byte size of targetURL without downloading its
// payload by checking HEAD Content-Length and jsDelivr weak ETag hex lengths.
func ProbeURLSize(ctx context.Context, client *http.Client, targetURL string) (int64, string, error) {
	raw := strings.TrimSpace(targetURL)
	if raw == "" {
		return 0, "", errors.New("geo: empty URL")
	}
	if client == nil {
		client = defaultHTTPClient(8 * time.Second)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, raw, nil)
	if err != nil {
		return 0, "", sourceError("probe", raw, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", sourceError("probe", raw, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, "", sourceHTTPStatus(resp.StatusCode)
	}
	if resp.ContentLength > 0 {
		return resp.ContentLength, "content-length", nil
	}
	if sz, ok := ParseJSDelivrETagSize(resp.Header.Get("ETag")); ok {
		return sz, "etag-hex", nil
	}
	return 0, "unknown", nil
}

// UpdateGeoIPFile streams primaryURLs to a sibling temporary file, validates
// protobuf GeoIPList structure with O(1) heap, and atomically replaces destPath.
// When maxBytes <= 0 it defaults to 64 MiB. When fallbackToLite is true and all
// primaryURLs fail (including size-limit violations), it falls back to
// DefaultMetaCubeXGeoIPLiteURLs.
func (u *Updater) UpdateGeoIPFile(ctx context.Context, destPath string, maxBytes int64, primaryURLs []string, fallbackToLite bool) (UpdateResult, error) {
	return u.updateDatWithFallback(ctx, destPath, "geoip", maxBytes, primaryURLs, DefaultMetaCubeXGeoIPLiteURLs, fallbackToLite)
}

// UpdateGeoSiteFile streams primaryURLs to a sibling temporary file, validates
// protobuf GeoSiteList structure with O(1) heap, and atomically replaces destPath.
func (u *Updater) UpdateGeoSiteFile(ctx context.Context, destPath string, maxBytes int64, primaryURLs []string, fallbackToLite bool) (UpdateResult, error) {
	return u.updateDatWithFallback(ctx, destPath, "geosite", maxBytes, primaryURLs, DefaultMetaCubeXGeoSiteLiteURLs, fallbackToLite)
}

func (u *Updater) updateDatWithFallback(ctx context.Context, destPath, kind string, maxBytes int64, primaryURLs, liteURLs []string, fallbackToLite bool) (UpdateResult, error) {
	limit := maxBytes
	if limit <= 0 {
		limit = defaultStreamMaxBytes
	}
	if len(primaryURLs) == 0 {
		return u.streamAndReplaceDat(ctx, destPath, liteURLs, kind, limit)
	}
	res, err := u.streamAndReplaceDat(ctx, destPath, primaryURLs, kind, limit)
	if err == nil || ctx.Err() != nil || !fallbackToLite || slices.Equal(primaryURLs, liteURLs) {
		return res, err
	}
	fbRes, fbErr := u.streamAndReplaceDat(ctx, destPath, liteURLs, kind, limit)
	if fbErr != nil {
		return UpdateResult{}, fmt.Errorf("%w (fallback to lite also failed: %v)", err, fbErr)
	}
	fbRes.FellBackToLite = true
	fbRes.PrimaryErr = err
	return fbRes, nil
}

func (u *Updater) streamAndReplaceDat(ctx context.Context, destPath string, urls []string, kind string, maxBytes int64) (UpdateResult, error) {
	client := u.Client
	if client == nil {
		client = defaultHTTPClient(defaultRequestTimeout)
	}
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return UpdateResult{}, err
	}
	var lastErr error
	for _, rawURL := range urls {
		if err := ctx.Err(); err != nil {
			return UpdateResult{}, err
		}
		if strings.TrimSpace(rawURL) == "" {
			continue
		}
		tmpFile, err := os.CreateTemp(dir, ".geo-update-*.tmp")
		if err != nil {
			return UpdateResult{}, err
		}
		tmpPath := tmpFile.Name()
		written, dlErr := streamURLToWriter(ctx, client, rawURL, tmpFile, maxBytes)
		syncErr := tmpFile.Sync()
		closeErr := tmpFile.Close()
		if dlErr != nil {
			_ = os.Remove(tmpPath)
			lastErr = sourceError("fetch", rawURL, dlErr)
			continue
		}
		if syncErr != nil || closeErr != nil {
			_ = os.Remove(tmpPath)
			if syncErr != nil {
				return UpdateResult{}, syncErr
			}
			return UpdateResult{}, closeErr
		}
		if err := validateProtoListFile(tmpPath, kind); err != nil {
			_ = os.Remove(tmpPath)
			lastErr = sourceError("validate", rawURL, err)
			continue
		}
		if err := ctx.Err(); err != nil {
			_ = os.Remove(tmpPath)
			return UpdateResult{}, err
		}
		if err := os.Chmod(tmpPath, 0o644); err != nil {
			_ = os.Remove(tmpPath)
			return UpdateResult{}, err
		}
		if err := os.Rename(tmpPath, destPath); err != nil {
			_ = os.Remove(tmpPath)
			return UpdateResult{}, err
		}
		return UpdateResult{UsedURL: rawURL, SizeBytes: written}, nil
	}
	if lastErr == nil {
		return UpdateResult{}, errors.New("geo: no download URLs provided")
	}
	return UpdateResult{}, lastErr
}

func streamURLToWriter(ctx context.Context, client *http.Client, rawURL string, dst io.Writer, maxBytes int64) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return 0, sourceHTTPStatus(resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return 0, fmt.Errorf("%w: remote content-length %d > %d", ErrSizeLimit, resp.ContentLength, maxBytes)
	}
	if resp.ContentLength <= 0 {
		if etagSize, ok := ParseJSDelivrETagSize(resp.Header.Get("ETag")); ok && etagSize > maxBytes {
			return 0, fmt.Errorf("%w: remote etag size %d > %d", ErrSizeLimit, etagSize, maxBytes)
		}
	}
	limited := &io.LimitedReader{R: resp.Body, N: maxBytes}
	n, err := io.Copy(dst, limited)
	if err != nil {
		return n, err
	}
	if limited.N == 0 {
		return n, checkEOF(resp.Body, maxBytes)
	}
	return n, nil
}

type updater struct {
	cfg          UpdateConfig
	format       Format
	wantedCodes  []string
	maxBytes     int64
	client       *http.Client
	now          func() time.Time
	etagURL      string
	etag         string
	lastModified string
	stamp        fileStamp // identity of the committed representation for HTTP validators
}

func newUpdater(cfg UpdateConfig, format Format, wantedCodes []string, defaultMaxBytes int64) (*updater, error) {
	cfg.Source = strings.ToLower(strings.TrimSpace(cfg.Source))
	cfg.AccountID = strings.TrimSpace(cfg.AccountID)
	cfg.LicenseKey = strings.TrimSpace(cfg.LicenseKey)
	cfg.LicenseKeyFile = strings.TrimSpace(cfg.LicenseKeyFile)

	if cfg.Interval < 0 {
		return nil, errors.New("geo: update Interval must not be negative")
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = defaultRequestTimeout
	}
	maxBytes := cfg.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxBytes
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if !IsSupportedGeoIPSource(cfg.Source) {
		return nil, fmt.Errorf("geo: unsupported GeoIP update source %q", cfg.Source)
	}
	switch cfg.Source {
	case SourceMaxMindCity, SourceMaxMindCountry, SourceMaxMindASN:
		if cfg.AccountID == "" {
			return nil, fmt.Errorf("geo: source %q requires AccountID", cfg.Source)
		}
		if cfg.LicenseKey == "" && cfg.LicenseKeyFile == "" {
			return nil, fmt.Errorf("geo: source %q requires LicenseKey or LicenseKeyFile", cfg.Source)
		}
	case SourceURL:
		cleaned := make([]string, 0, len(cfg.URLs))
		for _, raw := range cfg.URLs {
			if s := strings.TrimSpace(raw); s != "" {
				cleaned = append(cleaned, s)
			}
		}
		if len(cleaned) == 0 {
			return nil, errors.New("geo: source \"url\" requires at least one URL")
		}
		cfg.URLs = cleaned
	}
	client := cfg.HTTPClient
	if client == nil {
		client = defaultHTTPClient(cfg.RequestTimeout)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	if defaultMaxBytes > 0 {
		// An update must also be reloadable under the Provider's file limit.
		maxBytes = min(maxBytes, defaultMaxBytes)
	}
	return &updater{cfg: cfg, format: format, wantedCodes: wantedCodes, maxBytes: maxBytes, client: client, now: nowFn}, nil
}

func (u *updater) resolveURLs() []string {
	if u.cfg.Source == SourceURL {
		return append([]string(nil), u.cfg.URLs...)
	}
	return PresetURLs(u.cfg.Source, u.now())
}

func (u *updater) isMaxMind() bool {
	return u.cfg.Source == SourceMaxMindCity || u.cfg.Source == SourceMaxMindCountry || u.cfg.Source == SourceMaxMindASN
}

func (u *updater) licenseKey() (string, error) {
	if u.cfg.LicenseKey != "" {
		return u.cfg.LicenseKey, nil
	}
	if u.cfg.LicenseKeyFile == "" {
		return "", nil
	}
	raw, err := fsx.ReadProtectedFile(u.cfg.LicenseKeyFile, fsx.ReadPolicy{
		MaxBytes:        maxLicenseKeyBytes,
		Permissions:     fsx.GroupReadable,
		RequireNonEmpty: true,
	})
	if err != nil {
		return "", fmt.Errorf("geo: read license key file: %w", err)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return "", errors.New("geo: license key file is empty")
	}
	return key, nil
}

func (u *updater) fetchAndCommit(ctx context.Context, destPath string) (UpdateResult, *snapshot, error) {
	var licKey string
	if u.isMaxMind() {
		var err error
		licKey, err = u.licenseKey()
		if err != nil {
			return UpdateResult{}, nil, err
		}
	}
	urls := u.resolveURLs()
	res, snap, err := u.fetchFromURLs(ctx, destPath, urls, licKey, u.maxBytes)
	if err == nil || ctx.Err() != nil || !u.cfg.FallbackToLite || slices.Equal(urls, DefaultMetaCubeXGeoIPLiteURLs) {
		return res, snap, err
	}
	fbRes, fbSnap, fbErr := u.fetchFromURLs(ctx, destPath, DefaultMetaCubeXGeoIPLiteURLs, "", u.maxBytes)
	if fbErr != nil {
		return UpdateResult{}, nil, fmt.Errorf("%w (fallback to lite also failed: %v)", err, fbErr)
	}
	fbRes.FellBackToLite = true
	fbRes.PrimaryErr = err
	return fbRes, fbSnap, nil
}

func (u *updater) fetchFromURLs(ctx context.Context, destPath string, urls []string, licKey string, limit int64) (UpdateResult, *snapshot, error) {
	var lastErr error
	for _, rawURL := range urls {
		if err := ctx.Err(); err != nil {
			return UpdateResult{}, nil, err
		}
		if u.etagURL == rawURL && !u.matchesDestination(destPath) {
			u.etagURL = ""
		}
		payload, etag, lastMod, notMod, err := u.downloadPayload(ctx, rawURL, licKey, limit)
		if err == nil && notMod && !u.matchesDestination(destPath) {
			// The file changed while the conditional request was in flight.
			u.etagURL = ""
			payload, etag, lastMod, notMod, err = u.downloadPayload(ctx, rawURL, licKey, limit)
		}
		if err != nil {
			lastErr = sourceError("fetch", rawURL, err)
			continue
		}
		if notMod {
			return UpdateResult{UsedURL: rawURL, NotModified: true}, nil, nil
		}
		dbPayload, err := extractDatabasePayload(payload, rawURL, limit)
		if err != nil {
			lastErr = sourceError("extract", rawURL, err)
			continue
		}
		fmtChoice := u.format
		if fmtChoice == FormatAuto {
			fmtChoice = DetectFormat(dbPayload)
		}
		if fmtChoice == FormatGeoIPDat {
			if err := validateGeoIPDatWire(dbPayload); err != nil {
				lastErr = sourceError("validate", rawURL, err)
				continue
			}
		}
		opts := []OpenOption{WithFormat(fmtChoice), WithMaxBytes(limit)}
		if len(u.wantedCodes) > 0 {
			opts = append(opts, WithWantedCodes(u.wantedCodes...))
		}
		db, err := OpenBytes(dbPayload, opts...)
		if err != nil {
			lastErr = sourceError("validate", rawURL, err)
			continue
		}
		staged, err := fsx.StageFileAtomic(destPath, dbPayload, fsx.WriteOptions{Perm: 0o644, SyncFile: true})
		if err != nil {
			return UpdateResult{}, nil, fmt.Errorf("geo: stage %q: %w", destPath, err)
		}
		stamp, err := statFileStamp(staged.TempPath())
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			_, err = staged.Commit()
		}
		if err != nil {
			staged.Discard()
			return UpdateResult{}, nil, fmt.Errorf("geo: commit %q: %w", destPath, err)
		}
		u.etagURL, u.etag, u.lastModified, u.stamp = rawURL, etag, lastMod, stamp
		return UpdateResult{UsedURL: rawURL, SizeBytes: int64(len(dbPayload))}, &snapshot{db: db, stamp: stamp}, nil
	}
	if lastErr == nil {
		lastErr = errors.New("geo: update failed")
	}
	return UpdateResult{}, nil, lastErr
}

func (u *updater) matchesDestination(path string) bool {
	stamp, err := statFileStamp(path)
	return err == nil && u.stamp.matches(stamp)
}

func (u *updater) downloadPayload(ctx context.Context, rawURL, licenseKey string, limit int64) ([]byte, string, string, bool, error) {
	reqCtx, cancel := context.WithTimeout(ctx, u.cfg.RequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", "", false, err
	}
	if u.isMaxMind() && licenseKey != "" {
		req.SetBasicAuth(u.cfg.AccountID, licenseKey)
	}
	if u.etagURL == rawURL && u.etag != "" {
		req.Header.Set("If-None-Match", u.etag)
	}
	if u.etagURL == rawURL && u.lastModified != "" {
		req.Header.Set("If-Modified-Since", u.lastModified)
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return nil, "", "", false, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		if req.Header.Get("If-None-Match") == "" && req.Header.Get("If-Modified-Since") == "" {
			return nil, "", "", false, errUnconditional304
		}
		return nil, u.etag, u.lastModified, true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", "", false, sourceHTTPStatus(resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return nil, "", "", false, fmt.Errorf("%w: remote content-length %d > %d", ErrSizeLimit, resp.ContentLength, limit)
	}
	if resp.ContentLength <= 0 {
		if etagSize, ok := ParseJSDelivrETagSize(resp.Header.Get("ETag")); ok && etagSize > limit {
			return nil, "", "", false, fmt.Errorf("%w: remote etag size %d > %d", ErrSizeLimit, etagSize, limit)
		}
	}
	raw, err := readBounded(resp.Body, limit)
	if err != nil {
		return nil, "", "", false, err
	}
	return raw, strings.TrimSpace(resp.Header.Get("ETag")), strings.TrimSpace(resp.Header.Get("Last-Modified")), false, nil
}

func extractDatabasePayload(raw []byte, rawURL string, maxBytes int64) ([]byte, error) {
	if len(raw) < 2 || raw[0] != 0x1f || raw[1] != 0x8b {
		return raw, nil
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("gzip open: %w", err)
	}
	defer func() { _ = gz.Close() }()
	lowerURL := strings.ToLower(rawURL)
	if strings.Contains(lowerURL, ".tar.gz") || strings.Contains(lowerURL, ".tgz") || strings.Contains(lowerURL, "suffix=tar.gz") {
		// Count all expanded bytes, not just the selected database entry.
		// Reading to gzip EOF verifies the trailer even when the entry is first.
		expanded := &io.LimitedReader{R: gz, N: maxBytes}
		data, tarErr := extractFromTar(expanded, maxBytes)
		_, readErr := io.Copy(io.Discard, expanded)
		if readErr == nil && expanded.N == 0 {
			readErr = checkEOF(gz, maxBytes)
		}
		if readErr != nil {
			return nil, readErr
		}
		return data, tarErr
	}
	decompressed, err := readBounded(gz, maxBytes)
	if err != nil {
		return nil, err
	}
	if len(decompressed) >= 262 && string(decompressed[257:262]) == "ustar" {
		return extractFromTar(bytes.NewReader(decompressed), maxBytes)
	}
	return decompressed, nil
}

func extractFromTar(r io.Reader, maxBytes int64) ([]byte, error) {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("tar read: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		base := strings.ToLower(path.Base(hdr.Name))
		if !strings.HasSuffix(base, ".mmdb") && !strings.HasSuffix(base, ".dat") {
			continue
		}
		if hdr.Size > maxBytes {
			return nil, fmt.Errorf("%w: tar entry %s is %d bytes", ErrSizeLimit, hdr.Name, hdr.Size)
		}
		return readBounded(tr, maxBytes)
	}
	return nil, errors.New("tar archive contains no .mmdb or .dat database file")
}

func readBounded(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := iox.ReadAllMax(r, maxBytes)
	if errors.Is(err, iox.ErrLimitExceeded) {
		return nil, fmt.Errorf("%w: payload exceeds %d bytes", ErrSizeLimit, maxBytes)
	}
	return data, err
}

// checkEOF distinguishes an exact limit from overflow without computing limit+1.
func checkEOF(r io.Reader, limit int64) error {
	var extra [1]byte
	_, err := io.ReadFull(r, extra[:])
	switch err {
	case io.EOF:
		return nil
	case nil:
		return fmt.Errorf("%w: payload exceeds %d bytes", ErrSizeLimit, limit)
	default:
		return err
	}
}
