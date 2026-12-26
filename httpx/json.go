package httpx

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/fastabc/fastkit/jsonx"
)

// DefaultMaxJSONBytes caps JSON request bodies when maxBytes <= 0.
const DefaultMaxJSONBytes int64 = 128 << 10

var (
	// ErrInvalidJSON reports malformed JSON, unknown fields, or trailing tokens.
	ErrInvalidJSON = errors.New("httpx: invalid JSON payload")
	// ErrBodyTooLarge reports a request body exceeding the configured byte cap.
	ErrBodyTooLarge = errors.New("httpx: request body too large")
)

type decodeConfig struct {
	jsonxOpts jsonx.Options
}

// DecodeOption customizes DecodeJSON and DecodeOptionalJSON.
type DecodeOption func(*decodeConfig)

// WithAllowUnknownFields disables strict DisallowUnknownFields checking.
func WithAllowUnknownFields() DecodeOption {
	return func(c *decodeConfig) { c.jsonxOpts.DisallowUnknownFields = false }
}

// WithJSONOptions replaces the jsonx.Options policy used by DecodeJSON and
// DecodeOptionalJSON (duplicate-key mode, nesting depth, top-level object/null
// rules, and unknown-field enforcement).
func WithJSONOptions(opts jsonx.Options) DecodeOption {
	return func(c *decodeConfig) {
		c.jsonxOpts = opts
	}
}

type maxBytesTracker struct {
	r        io.Reader
	exceeded bool
}

func (m *maxBytesTracker) Read(p []byte) (int, error) {
	n, err := m.r.Read(p)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			m.exceeded = true
		}
	}
	return n, err
}

// DecodeJSON decodes a single JSON value via jsonx.DecodeOne with bounded body
// size, exact duplicate-key rejection, valid UTF-8/surrogate checks,
// unknown-field rejection by default, and trailing EOF verification.
func DecodeJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any, opts ...DecodeOption) error {
	return decodeJSON(w, r, maxBytes, dst, false, opts...)
}

// DecodeOptionalJSON behaves like DecodeJSON except an empty body returns nil
// without modifying dst.
func DecodeOptionalJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any, opts ...DecodeOption) error {
	return decodeJSON(w, r, maxBytes, dst, true, opts...)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any, allowEmpty bool, opts ...DecodeOption) error {
	if r == nil {
		if allowEmpty {
			return nil
		}
		return ErrInvalidJSON
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxJSONBytes
	}
	// Reject a known oversized body before reading from r.Body.
	if r.ContentLength > maxBytes {
		return ErrBodyTooLarge
	}
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return ErrInvalidJSON
	}
	cfg := decodeConfig{
		jsonxOpts: jsonx.Options{
			DisallowUnknownFields: true,
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	tracker := &maxBytesTracker{r: http.MaxBytesReader(w, r.Body, maxBytes)}
	err := jsonx.DecodeOne(tracker, maxBytes, dst, cfg.jsonxOpts)
	if err == nil {
		return nil
	}
	if tracker.exceeded || errors.Is(err, jsonx.ErrTooLarge) {
		return ErrBodyTooLarge
	}
	if errors.Is(err, jsonx.ErrEmpty) && allowEmpty {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrInvalidJSON, err)
}

// WriteJSON marshals v completely before writing status and headers so
// serialization errors never emit a truncated 2xx response.
func WriteJSON(w http.ResponseWriter, status int, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"response encoding failed"}` + "\n"))
		return err
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, err = w.Write(append(body, '\n'))
	return err
}

// WithMaxBodyBytes enforces a route-specific request body byte ceiling.
// ContentLength > limit is rejected immediately; streaming bodies are wrapped
// with http.MaxBytesReader.
func WithMaxBodyBytes(limit int64, onTooLarge http.HandlerFunc) func(http.Handler) http.Handler {
	if limit <= 0 {
		limit = 1 << 20
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength > limit {
				if onTooLarge != nil {
					onTooLarge(w, r)
					return
				}
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			next.ServeHTTP(w, r)
		})
	}
}
