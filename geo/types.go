package geo

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"
)

// Format identifies the underlying GeoIP database encoding.
type Format string

const (
	// FormatAuto detects MMDB v2 or GeoIP.dat from the payload.
	FormatAuto Format = "auto"
	// FormatMMDB selects MaxMind DB binary format v2 (.mmdb).
	FormatMMDB Format = "mmdb"
	// FormatGeoIPDat selects V2Ray/Mihomo protobuf GeoIPList format (.dat).
	FormatGeoIPDat Format = "dat"

	// DefaultMaxBytes caps database reads and decompressed download payloads.
	DefaultMaxBytes int64 = 256 << 20

	mmdbMarkerWindow = 128 << 10
)

var (
	mmdbMetadataMarker = []byte("\xab\xcd\xefMaxMind.com")

	// ErrUnsupportedFormat reports a payload that is neither valid MMDB v2 nor GeoIP.dat.
	ErrUnsupportedFormat = errors.New("geoip: unsupported database format")
	// ErrSizeLimit reports a file or decompressed payload exceeding MaxBytes.
	ErrSizeLimit = errors.New("geoip: database exceeds maximum allowed size")

	nonPublicPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("2001:db8::/32"),
	}
)

// Location holds coarse geolocation fields resolved for an IP address.
type Location struct {
	Country     string
	CountryCode string
	Region      string
	City        string
}

// IsZero reports whether all location fields are empty.
func (l Location) IsZero() bool {
	return l.Country == "" && l.CountryCode == "" && l.Region == "" && l.City == ""
}

// ASN holds Autonomous System metadata resolved for an IP address.
type ASN struct {
	Number uint32
	Org    string
}

// IsZero reports whether no ASN metadata is present.
func (a ASN) IsZero() bool {
	return a.Number == 0 && a.Org == ""
}

// Metadata describes a loaded immutable DB snapshot.
type Metadata struct {
	Format       Format
	DatabaseType string
	BuildEpoch   uint64
	IPVersion    uint16
	NodeCount    uint32
	RecordSize   uint16
	CodeCount    int
	ByteSize     int
	LoadedAt     time.Time
}

type openOptions struct {
	format         Format
	wantedCodes    map[string]struct{}
	maxBytes       int64
	membershipOnly bool
}

// OpenOption configures OpenBytes and OpenFile.
type OpenOption func(*openOptions)

// WithFormat overrides automatic database format detection.
func WithFormat(format Format) OpenOption {
	return func(o *openOptions) {
		o.format = normalizeFormat(format)
	}
}

// WithWantedCodes restricts GeoIP.dat loading to the specified uppercase tags
// (such as "CN", "US", or "PRIVATE"), skipping unwanted entries via Seek on
// file loads to minimize heap allocation. It has no effect on MMDB databases.
func WithWantedCodes(codes ...string) OpenOption {
	return func(o *openOptions) {
		o.wantedCodes = normalizeWantedSet(codes)
	}
}

// WithMembershipOnly skips the GeoIP.dat country lookup index for hosts
// that only use MatchCode, Codes, or Prefixes. LookupCountry and
// LookupLocation then return empty results. It has no effect on MMDB.
func WithMembershipOnly() OpenOption {
	return func(o *openOptions) { o.membershipOnly = true }
}

// WithMaxBytes overrides the maximum file or payload size (defaults to 256 MiB).
func WithMaxBytes(maxBytes int64) OpenOption {
	return func(o *openOptions) {
		if maxBytes > 0 {
			o.maxBytes = maxBytes
		}
	}
}

func resolveOpenOptions(opts []OpenOption) openOptions {
	cfg := openOptions{
		format:   FormatAuto,
		maxBytes: DefaultMaxBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.format == "" {
		cfg.format = FormatAuto
	}
	if cfg.maxBytes <= 0 {
		cfg.maxBytes = DefaultMaxBytes
	}
	return cfg
}

func normalizeFormat(raw Format) Format {
	switch Format(strings.ToLower(strings.TrimSpace(string(raw)))) {
	case "", FormatAuto:
		return FormatAuto
	case FormatMMDB:
		return FormatMMDB
	case FormatGeoIPDat, "geoip.dat":
		return FormatGeoIPDat
	default:
		return Format(strings.ToLower(strings.TrimSpace(string(raw))))
	}
}

func validConfiguredFormat(raw Format) bool {
	switch normalizeFormat(raw) {
	case FormatAuto, FormatMMDB, FormatGeoIPDat:
		return true
	default:
		return false
	}
}

func normalizeWantedSet(codes []string) map[string]struct{} {
	if len(codes) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(codes))
	for _, c := range codes {
		tag := strings.ToUpper(strings.TrimSpace(c))
		if tag != "" {
			out[tag] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// DB is an immutable, lock-free IP geolocation database backed by either MMDB v2
// or V2Ray/Mihomo GeoIP.dat.
type DB struct {
	meta Metadata
	mmdb *mmdbReader
	dat  *datReader
}

// DetectFormat inspects data and returns FormatMMDB, FormatGeoIPDat, or "".
func DetectFormat(data []byte) Format {
	if hasMMDBMarker(data) {
		return FormatMMDB
	}
	if looksLikeGeoIPDat(data, int64(len(data))) {
		return FormatGeoIPDat
	}
	return ""
}

func hasMMDBMarker(tail []byte) bool {
	start := max(0, len(tail)-mmdbMarkerWindow)
	return bytes.LastIndex(tail[start:], mmdbMetadataMarker) >= 0
}

// OpenBytes parses an MMDB v2 or GeoIP.dat byte slice into an immutable DB.
// Callers may mutate data after OpenBytes returns when parsing GeoIP.dat; for
// MMDB v2, OpenBytes retains a private immutable copy of data.
func OpenBytes(data []byte, opts ...OpenOption) (*DB, error) {
	cfg := resolveOpenOptions(opts)
	if int64(len(data)) > cfg.maxBytes {
		return nil, fmt.Errorf("%w: %d > %d", ErrSizeLimit, len(data), cfg.maxBytes)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: empty payload", ErrUnsupportedFormat)
	}

	format := cfg.format
	if format == FormatAuto {
		format = DetectFormat(data)
	}
	switch format {
	case FormatMMDB:
		cp := slices.Clone(data)
		r, meta, err := parseMMDB(cp)
		if err != nil {
			return nil, err
		}
		meta.ByteSize = len(cp)
		meta.LoadedAt = time.Now().UTC()
		return &DB{meta: meta, mmdb: r}, nil
	case FormatGeoIPDat:
		r, meta, err := parseGeoIPDatBytes(data, cfg)
		if err != nil {
			return nil, err
		}
		meta.ByteSize = len(data)
		meta.LoadedAt = time.Now().UTC()
		return &DB{meta: meta, dat: r}, nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedFormat, cfg.format)
	}
}

// OpenFile opens a regular .mmdb or .dat file without mmap. For GeoIP.dat files
// it streams sequentially and skips unwanted tags via Seek when WithWantedCodes
// is provided.
func OpenFile(path string, opts ...OpenOption) (*DB, error) {
	db, _, err := openFileWithStamp(path, opts...)
	return db, err
}

func openFileWithStamp(path string, opts ...OpenOption) (*DB, fileStamp, error) {
	cfg := resolveOpenOptions(opts)
	p := strings.TrimSpace(path)
	if p == "" {
		return nil, fileStamp{}, errors.New("geoip: empty database path")
	}

	f, info, err := openRegularFile(p)
	if err != nil {
		return nil, fileStamp{}, err
	}
	defer func() { _ = f.Close() }()
	size := info.Size()
	if size <= 0 {
		return nil, fileStamp{}, fmt.Errorf("%w: empty file %q", ErrUnsupportedFormat, p)
	}
	if size > cfg.maxBytes {
		return nil, fileStamp{}, fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrSizeLimit, p, size, cfg.maxBytes)
	}

	format := cfg.format
	if format == FormatAuto {
		format, err = detectFileFormat(f, size)
		if err != nil {
			return nil, fileStamp{}, err
		}
	}

	switch format {
	case FormatMMDB:
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, fileStamp{}, err
		}
		data, err := readMMDBSnapshot(f, size, cfg.maxBytes)
		if err != nil {
			return nil, fileStamp{}, fmt.Errorf("geoip: read %q: %w", p, err)
		}
		r, meta, err := parseMMDB(data)
		if err != nil {
			return nil, fileStamp{}, err
		}
		meta.ByteSize = len(data)
		meta.LoadedAt = time.Now().UTC()
		return &DB{meta: meta, mmdb: r}, fileStamp{info: info}, nil
	case FormatGeoIPDat:
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, fileStamp{}, err
		}
		r, meta, err := openGeoIPDatFile(f, size, cfg)
		if err != nil {
			return nil, fileStamp{}, err
		}
		meta.ByteSize = int(size)
		meta.LoadedAt = time.Now().UTC()
		return &DB{meta: meta, dat: r}, fileStamp{info: info}, nil
	default:
		return nil, fileStamp{}, fmt.Errorf("%w: %q", ErrUnsupportedFormat, cfg.format)
	}
}

// openRegularFile avoids opening static special files, such as a named
// pipe that can block in open, and rechecks the opened descriptor.
func openRegularFile(path string) (*os.File, os.FileInfo, error) {
	pathInfo, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if !pathInfo.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("geo: %q is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("geo: %q is not a regular file", path)
	}
	return f, info, nil
}

// readMMDBSnapshot allocates exactly the descriptor's observed size rather
// than io.ReadAll's growing buffers. Reject a concurrently resized file;
// callers can retry and keep their last known good database meanwhile.
func readMMDBSnapshot(r io.Reader, size, maxBytes int64) ([]byte, error) {
	if size < 0 || size > maxBytes || uint64(size) > uint64(^uint(0)>>1) {
		return nil, ErrSizeLimit
	}
	data := make([]byte, int(size))
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}
	var extra [1]byte
	if _, err := io.ReadFull(r, extra[:]); err != io.EOF {
		if err != nil {
			return nil, err
		}
		if size == maxBytes {
			return nil, ErrSizeLimit
		}
		return nil, errors.New("database grew while reading")
	}
	return data, nil
}

func detectFileFormat(f *os.File, size int64) (Format, error) {
	tailLen := min(size, int64(mmdbMarkerWindow))
	if _, err := f.Seek(size-tailLen, io.SeekStart); err != nil {
		return "", err
	}
	tail := make([]byte, tailLen)
	if _, err := io.ReadFull(f, tail); err != nil {
		return "", err
	}
	if hasMMDBMarker(tail) {
		return FormatMMDB, nil
	}
	headLen := min(size, 64)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	head := make([]byte, headLen)
	if _, err := io.ReadFull(f, head); err != nil {
		return "", err
	}
	if looksLikeGeoIPDat(head, size) {
		return FormatGeoIPDat, nil
	}
	return "", ErrUnsupportedFormat
}

// LookupLocation returns coarse country/region/city metadata for addr.
func (d *DB) LookupLocation(addr netip.Addr) Location {
	if d == nil || !addr.IsValid() || addr.Zone() != "" {
		return Location{}
	}
	addr = addr.Unmap()
	if d.mmdb != nil {
		return d.mmdb.lookupLocation(addr)
	}
	if d.dat != nil {
		if cc := d.dat.lookupCountry(addr); cc != "" {
			return Location{CountryCode: cc}
		}
	}
	return Location{}
}

// LookupCountry returns the uppercase ISO 3166-1 alpha-2 country code for addr.
func (d *DB) LookupCountry(addr netip.Addr) string {
	if d == nil || !addr.IsValid() || addr.Zone() != "" {
		return ""
	}
	addr = addr.Unmap()
	if d.mmdb != nil {
		return d.mmdb.lookupCountry(addr)
	}
	if d.dat != nil {
		return d.dat.lookupCountry(addr)
	}
	return ""
}

// LookupASN returns Autonomous System metadata for addr on ASN MMDB databases.
func (d *DB) LookupASN(addr netip.Addr) ASN {
	if d == nil || !addr.IsValid() || addr.Zone() != "" || d.mmdb == nil {
		return ASN{}
	}
	return d.mmdb.lookupASN(addr.Unmap())
}

// MatchCode reports whether addr belongs to code (case-insensitive).
// On GeoIP.dat databases it executes a fast bart.Table lookup covering both ISO
// country codes and named categories (such as PRIVATE or CLOUDFLARE).
func (d *DB) MatchCode(addr netip.Addr, code string) bool {
	if d == nil || !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if d.dat != nil {
		tbl := d.dat.tableFor(code)
		return tbl != nil && tbl.Contains(addr)
	}
	tag := strings.ToUpper(strings.TrimSpace(code))
	return tag != "" && d.mmdb != nil && d.mmdb.lookupCountry(addr) == tag
}

// Prefixes enumerates all loaded CIDRs for code directly from bart.Table on
// GeoIP.dat databases without retaining a duplicate prefix slice in memory.
// It returns nil for MMDB databases.
func (d *DB) Prefixes(code string) []netip.Prefix {
	if d == nil || d.dat == nil {
		return nil
	}
	return d.dat.prefixes(code)
}

// Codes returns sorted uppercase tags loaded in a GeoIP.dat database, or nil for MMDB.
func (d *DB) Codes() []string {
	if d == nil || d.dat == nil {
		return nil
	}
	return d.dat.codes()
}

// Metadata returns descriptive metadata for this immutable snapshot.
func (d *DB) Metadata() Metadata {
	if d == nil {
		return Metadata{}
	}
	return d.meta
}

// LoadGeoIPFile streams a V2Ray/Mihomo GeoIP.dat file using Seek to skip
// unwanted entries when wantedCodes is non-empty.
func LoadGeoIPFile(path string, wantedCodes ...string) (*DB, error) {
	opts := []OpenOption{WithFormat(FormatGeoIPDat)}
	if len(wantedCodes) > 0 {
		opts = append(opts, WithWantedCodes(wantedCodes...))
	}
	return OpenFile(path, opts...)
}

// ParseGeoIP decodes a V2Ray/Mihomo GeoIPList protobuf payload.
func ParseGeoIP(data []byte, wantedCodes ...string) (*DB, error) {
	opts := []OpenOption{WithFormat(FormatGeoIPDat)}
	if len(wantedCodes) > 0 {
		opts = append(opts, WithWantedCodes(wantedCodes...))
	}
	return OpenBytes(data, opts...)
}

// ParseClientIP parses a raw client IP, X-Forwarded-For list entry, host:port,
// bracketed IPv6 address, zoned address, or CIDR prefix into an unmapped Addr.
// This is a geolocation input parser, not a trusted-proxy or authorization check.
func ParseClientIP(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, false
	}
	if comma := strings.IndexByte(s, ','); comma >= 0 {
		s = strings.TrimSpace(s[:comma])
	}
	if pfx, err := netip.ParsePrefix(s); err == nil {
		return pfx.Addr().Unmap(), true
	}
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap.Addr().WithZone("").Unmap(), true
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = s[1 : len(s)-1]
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.WithZone("").Unmap(), true
}

// IsNonPublicAddr reports whether addr is non-routable, private, loopback,
// link-local, multicast, CGNAT, documentation, or reserved space.
// It is a geolocation filter, not a network destination authorization policy.
func IsNonPublicAddr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
