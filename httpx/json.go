package httpx

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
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
	allowUnknownFields bool
}

// DecodeOption customizes DecodeJSON and DecodeOptionalJSON.
type DecodeOption func(*decodeConfig)

// WithAllowUnknownFields disables strict DisallowUnknownFields checking.
func WithAllowUnknownFields() DecodeOption {
	return func(c *decodeConfig) { c.allowUnknownFields = true }
}

// DecodeJSON decodes a single JSON value with bounded body size, unknown-field
// rejection by default, and trailing EOF verification.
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
	// Reject a known oversized body even if its malformed prefix would
	// otherwise make encoding/json stop before the streaming limit.
	if r.ContentLength > maxBytes {
		return ErrBodyTooLarge
	}
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return ErrInvalidJSON
	}
	var cfg decodeConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes))
	if !cfg.allowUnknownFields {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) && allowEmpty {
			return nil
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return ErrBodyTooLarge
		}
		return ErrInvalidJSON
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return ErrBodyTooLarge
		}
		return ErrInvalidJSON
	}
	return nil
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
