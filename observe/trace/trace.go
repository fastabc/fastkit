// Package trace provides W3C Trace Context Level 1 propagation, without an exporter.
package trace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
)

const (
	// ParentHeader is the canonical HTTP header name for W3C traceparent.
	ParentHeader = "Traceparent"
	// StateHeader is the canonical HTTP header name for W3C tracestate.
	StateHeader = "Tracestate"
	// FlagSampled is the W3C Trace Context sampled flag bit.
	FlagSampled = byte(0x01)
	// MaxStateBytes bounds the total serialized size of accepted tracestate.
	MaxStateBytes = 512
	// MaxStateMembers bounds the maximum number of tracestate list members.
	MaxStateMembers = 32
)

var (
	errInvalidTraceParent = errors.New("observe: invalid W3C traceparent")
	errInvalidTraceState  = errors.New("observe: invalid W3C tracestate")
)

type traceContextKey struct{}

// Context holds a validated W3C Trace Context (version 00).
// Its zero value is invalid (Valid returns false).
type Context struct {
	traceID      [16]byte
	spanID       [8]byte
	flags        byte
	state        string
	remote       bool
	stateDropped bool
}

// New starts a new root W3C Trace Context with cryptographically
// random non-zero trace and span IDs. Roots are unsampled unless the host opts in.
func New() Context {
	return Context{
		traceID: randomNonZero16(),
		spanID:  randomNonZero8(),
		flags:   0,
	}
}

// FromParts constructs a validated Context from raw byte
// parts and an optional W3C tracestate string. It returns false when traceID
// or spanID is all-zero or state is non-empty and invalid.
func FromParts(traceID [16]byte, spanID [8]byte, flags byte, state string) (Context, bool) {
	if isZero16(traceID) || isZero8(spanID) {
		return Context{}, false
	}
	var cleanState string
	if state != "" {
		s, ok := sanitizeTraceState(state)
		if !ok {
			return Context{}, false
		}
		cleanState = s
	}
	return Context{
		traceID: traceID,
		spanID:  spanID,
		flags:   flags & FlagSampled,
		state:   cleanState,
	}, true
}

// ParseTraceParent parses a W3C Trace Context traceparent header value.
// Hex digits must be lowercase per W3C Trace Context Level 1/2.
func ParseTraceParent(raw string) (Context, error) {
	s := trimOWS(raw)
	if len(s) < 55 || s[2] != '-' || s[35] != '-' || s[52] != '-' {
		return Context{}, errInvalidTraceParent
	}
	var ver [1]byte
	if !decodeLowerHex(ver[:], s[0:2]) || ver[0] == 0xff {
		return Context{}, errInvalidTraceParent
	}
	if ver[0] == 0x00 && len(s) != 55 {
		return Context{}, errInvalidTraceParent
	}
	if ver[0] > 0x00 && len(s) > 55 {
		if s[55] != '-' || len(s) == 56 {
			return Context{}, errInvalidTraceParent
		}
		for i := 56; i < len(s); i++ {
			if s[i] < 0x20 || s[i] == 0x7f {
				return Context{}, errInvalidTraceParent
			}
		}
	}
	var tc Context
	var flags [1]byte
	if !decodeLowerHex(tc.traceID[:], s[3:35]) ||
		!decodeLowerHex(tc.spanID[:], s[36:52]) ||
		!decodeLowerHex(flags[:], s[53:55]) {
		return Context{}, errInvalidTraceParent
	}
	if isZero16(tc.traceID) || isZero8(tc.spanID) {
		return Context{}, errInvalidTraceParent
	}
	tc.flags = flags[0] & FlagSampled
	tc.remote = true
	return tc, nil
}

// Extract extracts a validated W3C Trace Context from HTTP headers.
// Multiple traceparent headers are rejected; invalid tracestate is dropped
// without invalidating a valid traceparent.
func Extract(h http.Header) (Context, bool) {
	if h == nil {
		return Context{}, false
	}
	vals := h.Values(ParentHeader)
	if len(vals) != 1 {
		return Context{}, false
	}
	tc, err := ParseTraceParent(vals[0])
	if err != nil {
		return Context{}, false
	}
	state, ok := parseTraceStateHeaders(h.Values(StateHeader))
	tc.state = state
	tc.stateDropped = !ok
	return tc, true
}

// ExtractOrStart extracts a valid W3C Trace Context from h or starts a
// fresh root trace (never carrying over inbound tracestate on fallback).
func ExtractOrStart(h http.Header) Context {
	if tc, ok := Extract(h); ok {
		return tc
	}
	return New()
}

// Valid reports whether tc carries non-zero trace and span IDs.
func (tc Context) Valid() bool {
	return !isZero16(tc.traceID) && !isZero8(tc.spanID)
}

// TraceIDBytes returns the raw 16-byte trace ID.
func (tc Context) TraceIDBytes() [16]byte { return tc.traceID }

// SpanIDBytes returns the raw 8-byte span ID.
func (tc Context) SpanIDBytes() [8]byte { return tc.spanID }

// TraceFlags returns the W3C trace-flags byte.
func (tc Context) TraceFlags() byte { return tc.flags }

// IsSampled reports whether the sampled flag bit is set.
func (tc Context) IsSampled() bool { return tc.flags&FlagSampled != 0 }

// TraceState returns the normalized W3C tracestate value, if any.
func (tc Context) TraceState() string { return tc.state }

// StateDropped reports that optional tracestate was rejected during extraction
// or best-effort normalization. It is a local diagnostic, not a wire flag.
// Absence of tracestate does not itself indicate a drop.
func (tc Context) StateDropped() bool { return tc.Valid() && tc.stateDropped }

// TraceID returns the lowercase 32-hex trace ID, or "" if invalid.
func (tc Context) TraceID() string {
	if !tc.Valid() {
		return ""
	}
	return hex.EncodeToString(tc.traceID[:])
}

// SpanID returns the lowercase 16-hex span ID, or "" if invalid.
func (tc Context) SpanID() string {
	if !tc.Valid() {
		return ""
	}
	return hex.EncodeToString(tc.spanID[:])
}

// TraceParent formats the W3C version 00 traceparent string, or "" if invalid.
func (tc Context) TraceParent() string {
	if !tc.Valid() {
		return ""
	}
	var buf [55]byte
	buf[0], buf[1], buf[2] = '0', '0', '-'
	hex.Encode(buf[3:35], tc.traceID[:])
	buf[35] = '-'
	hex.Encode(buf[36:52], tc.spanID[:])
	buf[52] = '-'
	hex.Encode(buf[53:55], []byte{tc.flags})
	return string(buf[:])
}

// WithTraceState returns a copy of tc with raw validated and normalized as its
// W3C tracestate. An empty or OWS-only raw string clears tracestate.
func (tc Context) WithTraceState(raw string) (Context, error) {
	if !tc.Valid() {
		return Context{}, errInvalidTraceParent
	}
	state, ok := sanitizeTraceState(raw)
	if !ok {
		return Context{}, errInvalidTraceState
	}
	tc.state = state
	tc.stateDropped = false
	return tc, nil
}

// WithOptionalTraceState replaces optional vendor state, retaining the valid
// identifiers even if the state is malformed or exceeds the local wire budget.
// On rejection TraceState is empty and StateDropped reports true. Use
// WithTraceState instead for strict configuration validation.
func (tc Context) WithOptionalTraceState(raw string) Context {
	if normalized, err := tc.WithTraceState(raw); err == nil {
		return normalized
	}
	if tc.Valid() {
		tc.state = ""
		tc.stateDropped = true
	}
	return tc
}

// ChildSpan derives a child Context sharing TraceID with a fresh SpanID.
// If tc is invalid, a fresh root trace is started.
func (tc Context) ChildSpan() Context {
	if !tc.Valid() {
		return New()
	}
	tc.spanID = randomNonZero8()
	tc.remote = false
	return tc
}

// Inject writes traceparent (and tracestate if present; otherwise clears stale
// tracestate) into h. Invalid contexts or nil headers are no-ops.
func (tc Context) Inject(h http.Header) {
	if h == nil || !tc.Valid() {
		return
	}
	h.Set(ParentHeader, tc.TraceParent())
	if tc.state != "" {
		h.Set(StateHeader, tc.state)
	} else {
		h.Del(StateHeader)
	}
}

// WithContext attaches a valid Context to ctx.
// A nil ctx defaults to context.Background(); an invalid tc is not stored.
func WithContext(ctx context.Context, tc Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !tc.Valid() {
		return ctx
	}
	return context.WithValue(ctx, traceContextKey{}, tc)
}

// FromContext retrieves a valid Context previously attached to ctx.
func FromContext(ctx context.Context) (Context, bool) {
	if ctx == nil {
		return Context{}, false
	}
	tc, ok := ctx.Value(traceContextKey{}).(Context)
	if !ok || !tc.Valid() {
		return Context{}, false
	}
	return tc, true
}

func parseTraceStateHeaders(vals []string) (string, bool) {
	if len(vals) == 0 {
		return "", true
	}
	var b strings.Builder
	for _, v := range vals {
		if v == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		// Reject unbounded input early before accumulating large header lines.
		if len(v) > MaxStateBytes*4-b.Len() {
			return "", false
		}
		b.WriteString(v)
	}
	return sanitizeTraceState(b.String())
}

func sanitizeTraceState(raw string) (string, bool) {
	if len(raw) > MaxStateBytes*4 {
		return "", false
	}
	var members [MaxStateMembers]string
	var keys [MaxStateMembers]string
	n := 0
	totalLen := 0

	for part := range strings.SplitSeq(raw, ",") {
		member := trimOWS(part)
		if member == "" {
			continue
		}
		if n >= MaxStateMembers {
			return "", false
		}
		key, val, ok := strings.Cut(member, "=")
		if !ok || !validTraceStateKey(key) || !validTraceStateValue(val) {
			return "", false
		}
		for i := range n {
			if keys[i] == key {
				return "", false
			}
		}
		if n > 0 {
			totalLen++
		}
		totalLen += len(member)
		if totalLen > MaxStateBytes {
			return "", false
		}
		keys[n] = key
		members[n] = member
		n++
	}
	return strings.Join(members[:n], ","), true
}

func validTraceStateKey(key string) bool {
	if key == "" || len(key) > 256 {
		return false
	}
	tenant, system, multi := strings.Cut(key, "@")
	if !multi {
		return isLowerAlpha(key[0]) && validTraceStateKeyChars(key)
	}
	if len(tenant) == 0 || len(tenant) > 241 || len(system) == 0 || len(system) > 14 {
		return false
	}
	if !isLowerAlphaOrDigit(tenant[0]) || !validTraceStateKeyChars(tenant) {
		return false
	}
	return isLowerAlpha(system[0]) && validTraceStateKeyChars(system)
}

func validTraceStateKeyChars(s string) bool {
	for i := range len(s) {
		c := s[i]
		if !isLowerAlphaOrDigit(c) && c != '_' && c != '-' && c != '*' && c != '/' {
			return false
		}
	}
	return true
}

func validTraceStateValue(val string) bool {
	if len(val) == 0 || len(val) > 256 {
		return false
	}
	for i := range len(val) {
		c := val[i]
		if c < 0x20 || c > 0x7e || c == ',' || c == '=' {
			return false
		}
	}
	return val[len(val)-1] != 0x20
}

func isLowerAlpha(c byte) bool        { return c >= 'a' && c <= 'z' }
func isLowerAlphaOrDigit(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') }

func trimOWS(s string) string {
	start := 0
	for start < len(s) && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	end := len(s)
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}

func decodeLowerHex(dst []byte, src string) bool {
	if len(src) != len(dst)*2 {
		return false
	}
	for i := range len(dst) {
		hi, ok1 := lowerHexNibble(src[i*2])
		lo, ok2 := lowerHexNibble(src[i*2+1])
		if !ok1 || !ok2 {
			return false
		}
		dst[i] = (hi << 4) | lo
	}
	return true
}

func lowerHexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	default:
		return 0, false
	}
}

func isZero16(b [16]byte) bool {
	var acc byte
	for _, v := range b {
		acc |= v
	}
	return acc == 0
}

func isZero8(b [8]byte) bool {
	var acc byte
	for _, v := range b {
		acc |= v
	}
	return acc == 0
}

func randomNonZero16() [16]byte {
	var b [16]byte
	for isZero16(b) {
		_, _ = rand.Read(b[:])
	}
	return b
}

func randomNonZero8() [8]byte {
	var b [8]byte
	for isZero8(b) {
		_, _ = rand.Read(b[:])
	}
	return b
}

// IsRemote reports whether this context identifies a received upstream span.
func (tc Context) IsRemote() bool { return tc.remote }

// WithRemote marks the provenance of a validated context during explicit bridging.
func (tc Context) WithRemote(remote bool) Context {
	if tc.Valid() {
		tc.remote = remote
	}
	return tc
}

// WithSampled returns a copy with an explicit host sampling decision.
func (tc Context) WithSampled(sampled bool) Context {
	if tc.Valid() && sampled {
		tc.flags |= FlagSampled
	} else {
		tc.flags &^= FlagSampled
	}
	return tc
}
