package observe

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
)

const (
	// TraceParentHeader is the canonical HTTP header name for W3C traceparent.
	TraceParentHeader = "Traceparent"
	// TraceStateHeader is the canonical HTTP header name for W3C tracestate.
	TraceStateHeader = "Tracestate"
	// TraceFlagSampled is the W3C Trace Context sampled flag bit.
	TraceFlagSampled = byte(0x01)
	// MaxTraceStateBytes bounds the total serialized size of accepted tracestate.
	MaxTraceStateBytes = 512
	// MaxTraceStateMembers bounds the maximum number of tracestate list members.
	MaxTraceStateMembers = 32
)

var (
	errInvalidTraceParent = errors.New("observe: invalid W3C traceparent")
	errInvalidTraceState  = errors.New("observe: invalid W3C tracestate")
)

type traceContextKey struct{}

// TraceContext holds a validated W3C Trace Context (version 00).
// Its zero value is invalid (Valid returns false).
type TraceContext struct {
	traceID [16]byte
	spanID  [8]byte
	flags   byte
	state   string
}

// NewTraceContext starts a new root W3C Trace Context with cryptographically
// random non-zero trace and span IDs and the sampled flag enabled.
func NewTraceContext() TraceContext {
	return TraceContext{
		traceID: randomNonZero16(),
		spanID:  randomNonZero8(),
		flags:   TraceFlagSampled,
	}
}

// NewTraceContextFromParts constructs a validated TraceContext from raw byte
// parts and an optional W3C tracestate string. It returns false when traceID
// or spanID is all-zero or state is non-empty and invalid.
func NewTraceContextFromParts(traceID [16]byte, spanID [8]byte, flags byte, state string) (TraceContext, bool) {
	if isZero16(traceID) || isZero8(spanID) {
		return TraceContext{}, false
	}
	var cleanState string
	if state != "" {
		s, ok := sanitizeTraceState(state)
		if !ok {
			return TraceContext{}, false
		}
		cleanState = s
	}
	return TraceContext{
		traceID: traceID,
		spanID:  spanID,
		flags:   flags,
		state:   cleanState,
	}, true
}

// ParseTraceParent parses a W3C Trace Context traceparent header value.
// Hex digits must be lowercase per W3C Trace Context Level 1/2.
func ParseTraceParent(raw string) (TraceContext, error) {
	s := trimOWS(raw)
	if len(s) < 55 || s[2] != '-' || s[35] != '-' || s[52] != '-' {
		return TraceContext{}, errInvalidTraceParent
	}
	var ver [1]byte
	if !decodeLowerHex(ver[:], s[0:2]) || ver[0] == 0xff {
		return TraceContext{}, errInvalidTraceParent
	}
	if ver[0] == 0x00 && len(s) != 55 {
		return TraceContext{}, errInvalidTraceParent
	}
	if ver[0] > 0x00 && len(s) > 55 {
		if s[55] != '-' || len(s) == 56 {
			return TraceContext{}, errInvalidTraceParent
		}
		for i := 56; i < len(s); i++ {
			if s[i] < 0x20 || s[i] == 0x7f {
				return TraceContext{}, errInvalidTraceParent
			}
		}
	}
	var tc TraceContext
	var flags [1]byte
	if !decodeLowerHex(tc.traceID[:], s[3:35]) ||
		!decodeLowerHex(tc.spanID[:], s[36:52]) ||
		!decodeLowerHex(flags[:], s[53:55]) {
		return TraceContext{}, errInvalidTraceParent
	}
	if isZero16(tc.traceID) || isZero8(tc.spanID) {
		return TraceContext{}, errInvalidTraceParent
	}
	tc.flags = flags[0]
	return tc, nil
}

// ExtractTraceContext extracts a validated W3C Trace Context from HTTP headers.
// Multiple traceparent headers are rejected; invalid tracestate is dropped
// without invalidating a valid traceparent.
func ExtractTraceContext(h http.Header) (TraceContext, bool) {
	if h == nil {
		return TraceContext{}, false
	}
	vals := h.Values(TraceParentHeader)
	if len(vals) != 1 {
		return TraceContext{}, false
	}
	tc, err := ParseTraceParent(vals[0])
	if err != nil {
		return TraceContext{}, false
	}
	if state, ok := parseTraceStateHeaders(h.Values(TraceStateHeader)); ok {
		tc.state = state
	}
	return tc, true
}

// ExtractOrStartTrace extracts a valid W3C Trace Context from h or starts a
// fresh root trace (never carrying over inbound tracestate on fallback).
func ExtractOrStartTrace(h http.Header) TraceContext {
	if tc, ok := ExtractTraceContext(h); ok {
		return tc
	}
	return NewTraceContext()
}

// Valid reports whether tc carries non-zero trace and span IDs.
func (tc TraceContext) Valid() bool {
	return !isZero16(tc.traceID) && !isZero8(tc.spanID)
}

// TraceIDBytes returns the raw 16-byte trace ID.
func (tc TraceContext) TraceIDBytes() [16]byte { return tc.traceID }

// SpanIDBytes returns the raw 8-byte span ID.
func (tc TraceContext) SpanIDBytes() [8]byte { return tc.spanID }

// TraceFlags returns the W3C trace-flags byte.
func (tc TraceContext) TraceFlags() byte { return tc.flags }

// IsSampled reports whether the sampled flag bit is set.
func (tc TraceContext) IsSampled() bool { return tc.flags&TraceFlagSampled != 0 }

// TraceState returns the normalized W3C tracestate value, if any.
func (tc TraceContext) TraceState() string { return tc.state }

// TraceID returns the lowercase 32-hex trace ID, or "" if invalid.
func (tc TraceContext) TraceID() string {
	if !tc.Valid() {
		return ""
	}
	return hex.EncodeToString(tc.traceID[:])
}

// SpanID returns the lowercase 16-hex span ID, or "" if invalid.
func (tc TraceContext) SpanID() string {
	if !tc.Valid() {
		return ""
	}
	return hex.EncodeToString(tc.spanID[:])
}

// TraceParent formats the W3C version 00 traceparent string, or "" if invalid.
func (tc TraceContext) TraceParent() string {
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
func (tc TraceContext) WithTraceState(raw string) (TraceContext, error) {
	if !tc.Valid() {
		return TraceContext{}, errInvalidTraceParent
	}
	if trimOWS(raw) == "" {
		tc.state = ""
		return tc, nil
	}
	state, ok := sanitizeTraceState(raw)
	if !ok {
		return TraceContext{}, errInvalidTraceState
	}
	tc.state = state
	return tc, nil
}

// ChildSpan derives a child TraceContext sharing TraceID with a fresh SpanID.
// If tc is invalid, a fresh root trace is started.
func (tc TraceContext) ChildSpan() TraceContext {
	if !tc.Valid() {
		return NewTraceContext()
	}
	tc.spanID = randomNonZero8()
	return tc
}

// Inject writes traceparent (and tracestate if present; otherwise clears stale
// tracestate) into h. Invalid contexts or nil headers are no-ops.
func (tc TraceContext) Inject(h http.Header) {
	if h == nil || !tc.Valid() {
		return
	}
	h.Set(TraceParentHeader, tc.TraceParent())
	if tc.state != "" {
		h.Set(TraceStateHeader, tc.state)
	} else {
		h.Del(TraceStateHeader)
	}
}

// WithTraceContext attaches a valid TraceContext to ctx.
// A nil ctx defaults to context.Background(); an invalid tc is not stored.
func WithTraceContext(ctx context.Context, tc TraceContext) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !tc.Valid() {
		return ctx
	}
	return context.WithValue(ctx, traceContextKey{}, tc)
}

// TraceContextFrom retrieves a valid TraceContext previously attached to ctx.
func TraceContextFrom(ctx context.Context) (TraceContext, bool) {
	if ctx == nil {
		return TraceContext{}, false
	}
	tc, ok := ctx.Value(traceContextKey{}).(TraceContext)
	if !ok || !tc.Valid() {
		return TraceContext{}, false
	}
	return tc, true
}

func parseTraceStateHeaders(vals []string) (string, bool) {
	if len(vals) == 0 {
		return "", false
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
		if b.Len()+len(v) > MaxTraceStateBytes*4 {
			return "", false
		}
		b.WriteString(v)
	}
	if b.Len() == 0 {
		return "", false
	}
	return sanitizeTraceState(b.String())
}

func sanitizeTraceState(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	var members [MaxTraceStateMembers]string
	var keys [MaxTraceStateMembers]string
	n := 0
	totalLen := 0

	for part := range strings.SplitSeq(raw, ",") {
		member := trimOWS(part)
		if member == "" {
			continue
		}
		if n >= MaxTraceStateMembers {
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
		if totalLen > MaxTraceStateBytes {
			return "", false
		}
		keys[n] = key
		members[n] = member
		n++
	}
	if n == 0 {
		return "", false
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
