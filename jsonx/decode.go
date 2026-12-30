// Package jsonx decodes bounded, single-value JSON with explicit structural
// and duplicate-key policies. It is independent of HTTP and uses only the
// standard library (via the sibling iox package for bounded input reads).
package jsonx

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/fastabc/fastkit/iox"
)

// KeyMode controls duplicate JSON object member names. Names are compared
// after JSON string unescaping, so "name" and "\u006eame" are identical.
type KeyMode uint8

const (
	// Exact rejects identical names, preserving case-sensitive map keys.
	Exact KeyMode = iota
	// StructFold additionally rejects Unicode simple-fold-equivalent names
	// in objects decoded into ordinary Go structs. This is deliberately
	// conservative even when two distinct field tags differ only by case.
	// Maps, untyped objects, RawMessage, and custom JSON unmarshaler objects
	// retain exact-key comparison; their additional semantics (including
	// aliases introduced by converting map keys) belong to the caller or
	// custom decoder.
	StructFold
	// AllowDuplicates delegates duplicate handling to encoding/json.
	AllowDuplicates
)

const (
	// DefaultMaxDepth bounds container nesting if Options.MaxDepth is zero.
	DefaultMaxDepth = 64
	// encoding/json itself rejects nesting beyond 10,000 containers.
	maxSupportedDepth = 10_000
)

// Options selects the structural and typed-decoding policy. The zero value
// permits any non-empty JSON value, rejects exact duplicate object keys, and
// limits nesting to DefaultMaxDepth. Invalid UTF-8, unpaired UTF-16 surrogate
// escapes, trailing content and over-limit inputs are always rejected.
type Options struct {
	RequireObject         bool
	RejectNull            bool // reject top-level null; nested null is permitted
	MaxDepth              int  // root container = 1, scalar = 0
	DuplicateKeys         KeyMode
	DisallowUnknownFields bool // encoding/json's typed unknown-field policy
}

// Errors are stable summaries. They never wrap input, field names, reader
// errors, or custom unmarshaler errors that could contain private data.
var (
	ErrInvalidLimit       = errors.New("jsonx: invalid byte limit")
	ErrInvalidOptions     = errors.New("jsonx: invalid options")
	ErrInvalidDestination = errors.New("jsonx: destination must be a non-nil pointer")
	ErrTooLarge           = errors.New("jsonx: input exceeds byte limit")
	ErrRead               = errors.New("jsonx: input read failed")
	ErrEmpty              = errors.New("jsonx: empty input")
	ErrInvalidUTF8        = errors.New("jsonx: invalid Unicode input")
	ErrInvalidJSON        = errors.New("jsonx: invalid JSON")
	ErrObjectRequired     = errors.New("jsonx: top-level object required")
	ErrNull               = errors.New("jsonx: top-level null is not allowed")
	ErrDepth              = errors.New("jsonx: nesting exceeds depth limit")
	ErrDuplicateKey       = errors.New("jsonx: duplicate object key")
	ErrTrailingData       = errors.New("jsonx: trailing data after JSON value")
	ErrUnknownField       = errors.New("jsonx: unknown object field")
	ErrInvalidValue       = errors.New("jsonx: invalid destination value")
)

// StrictObject returns a policy for typed request or configuration objects.
// It rejects null, unknown struct fields and ambiguous struct-key aliases.
// Map keys stay case-sensitive. MaxDepth follows Options (zero uses the
// default; invalid depths are reported by DecodeOne or DecodeBytes).
func StrictObject(maxDepth int) Options {
	return Options{RequireObject: true, RejectNull: true, DisallowUnknownFields: true,
		DuplicateKeys: StructFold, MaxDepth: maxDepth}
}

// DecodeOne reads all of r within maxBytes, then decodes exactly one value.
// The byte limit includes whitespace, and testing overflow may consume one
// extra byte. It does not close r or install a deadline. As with encoding/json,
// the caller should discard dst on error: typed decoding can partially fill
// it on a type error. Structural errors are checked before typed decoding.
func DecodeOne(r io.Reader, maxBytes int64, dst any, opts Options) error {
	if err := validateArgs(maxBytes, dst, &opts); err != nil {
		return err
	}
	if r == nil {
		return ErrRead
	}
	data, err := iox.ReadAllMax(r, maxBytes)
	if errors.Is(err, iox.ErrLimitExceeded) {
		return ErrTooLarge
	}
	if err != nil {
		return ErrRead
	}
	return decode(data, dst, opts)
}

// DecodeBytes is DecodeOne for an already-buffered input. The same byte and
// structural limits apply; the buffer is not copied or retained by jsonx.
func DecodeBytes(data []byte, maxBytes int64, dst any, opts Options) error {
	if err := validateArgs(maxBytes, dst, &opts); err != nil {
		return err
	}
	if int64(len(data)) > maxBytes {
		return ErrTooLarge
	}
	return decode(data, dst, opts)
}

func validateArgs(maxBytes int64, dst any, opts *Options) error {
	if maxBytes < 0 {
		return ErrInvalidLimit
	}
	if opts.MaxDepth < 0 || opts.MaxDepth > maxSupportedDepth || opts.DuplicateKeys > AllowDuplicates {
		return ErrInvalidOptions
	}
	if opts.MaxDepth == 0 {
		opts.MaxDepth = DefaultMaxDepth
	}
	v := reflect.ValueOf(dst)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return ErrInvalidDestination
	}
	return nil
}

func decode(data []byte, dst any, opts Options) error {
	// encoding/json repairs invalid UTF-8 and unpaired surrogate escapes to
	// U+FFFD. Reject these lossy representations before comparing key names.
	if !utf8.Valid(data) || !validSurrogates(data) {
		return ErrInvalidUTF8
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	first, err := d.Token()
	if err == io.EOF {
		return ErrEmpty
	}
	if err != nil {
		return ErrInvalidJSON
	}
	if opts.RejectNull && first == nil {
		return ErrNull
	}
	if opts.RequireObject && first != json.Delim('{') {
		return ErrObjectRequired
	}
	v := reflect.ValueOf(dst)
	scan := scanner{decoder: d, options: opts,
		inspect: opts.DuplicateKeys == StructFold || needsDestinationInspection(v.Elem())}
	if err := scan.value(first, destination{typ: v.Type(), val: v}, 0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return ErrTrailingData
	}

	// Decode only after validating the complete document. Keep the standard
	// typed decoder's tag, number, pointer and custom unmarshaler semantics.
	d = json.NewDecoder(bytes.NewReader(data))
	if opts.DisallowUnknownFields {
		d.DisallowUnknownFields()
	}
	if err := d.Decode(dst); err != nil {
		// encoding/json has no typed unknown-field error. The raw message is
		// used only to classify the error, never returned or wrapped.
		if strings.HasPrefix(err.Error(), "json: unknown field ") {
			return ErrUnknownField
		}
		return ErrInvalidValue
	}
	return nil
}

type scanner struct {
	decoder *json.Decoder
	options Options
	inspect bool
	fields  map[reflect.Type]structFields // invocation-local, no global cache
}

func (s *scanner) value(token json.Token, dest destination, depth int) error {
	switch token {
	case json.Delim('{'), json.Delim('['):
		depth++
		if depth > s.options.MaxDepth {
			return ErrDepth
		}
	default:
		// Scalar decoding can also follow initialized pointer/interface
		// chains. Stop cyclic chains before encoding/json enters them.
		// null follows the decoder's ordinary pointer-clearing semantics.
		if s.inspect && token != nil && dest.typ != nil &&
			(dest.typ.Kind() == reflect.Pointer || dest.typ.Kind() == reflect.Interface) {
			_, err := dest.normalized()
			return err
		}
		return nil
	}
	if s.inspect {
		var err error
		dest, err = dest.normalized()
		if err != nil {
			return err
		}
	} else {
		dest = destination{} // fresh ordinary schema: no cycle or folding checks needed
	}
	if token == json.Delim('[') {
		for i := 0; s.decoder.More(); i++ {
			next, err := s.decoder.Token()
			if err != nil {
				return ErrInvalidJSON
			}
			if err := s.value(next, dest.index(i), depth); err != nil {
				return err
			}
		}
		return s.close(']')
	}

	var fields structFields
	isStruct := dest.typ != nil && dest.typ.Kind() == reflect.Struct
	fold := isStruct && s.options.DuplicateKeys == StructFold
	if isStruct {
		fields = s.fieldsFor(dest.typ)
	}
	var seen map[string]struct{}
	if s.options.DuplicateKeys != AllowDuplicates {
		seen = make(map[string]struct{})
	}
	for s.decoder.More() {
		t, err := s.decoder.Token()
		key, ok := t.(string)
		if err != nil || !ok {
			return ErrInvalidJSON
		}
		cmp := key
		if fold {
			cmp = foldKey(key)
		}
		if seen != nil {
			if _, duplicate := seen[cmp]; duplicate {
				return ErrDuplicateKey
			}
			seen[cmp] = struct{}{}
		}
		next, err := s.decoder.Token()
		if err != nil {
			return ErrInvalidJSON
		}
		var folded string
		if fold {
			folded = cmp
		}
		child := dest.member(fields, key, folded)
		if err := s.value(next, child, depth); err != nil {
			return err
		}
	}
	return s.close('}')
}

func (s *scanner) close(want json.Delim) error {
	t, err := s.decoder.Token()
	if err != nil || t != want {
		return ErrInvalidJSON
	}
	return nil
}

func (s *scanner) fieldsFor(t reflect.Type) structFields {
	if s.fields == nil {
		s.fields = make(map[reflect.Type]structFields)
	}
	if found, ok := s.fields[t]; ok {
		return found
	}
	found := jsonFields(t)
	s.fields[t] = found
	return found
}
