package httpx

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fastabc/fastkit/jsonx"
)

func TestDecodeJSONStrictAndOptional(t *testing.T) {
	var dst struct {
		A int `json:"a"`
	}
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1,"extra":2}`))
	w := httptest.NewRecorder()
	if err := DecodeJSON(w, r, 1024, &dst); !errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("unknown field err = %v, want ErrInvalidJSON", err)
	}
	r2 := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1} {}`))
	if err := DecodeJSON(w, r2, 1024, &dst); !errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("trailing data err = %v, want ErrInvalidJSON", err)
	}
	r3 := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1234567890}`))
	if err := DecodeJSON(w, r3, 8, &dst); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("body limit err = %v, want ErrBodyTooLarge", err)
	}
	r4 := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(""))
	dst.A = 7
	if err := DecodeOptionalJSON(w, r4, 1024, &dst); err != nil || dst.A != 7 {
		t.Fatalf("DecodeOptionalJSON empty = (%v, %d)", err, dst.A)
	}

	// Unified jsonx engine rejects duplicate keys and unpaired surrogates by default.
	rDup := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1,"a":2}`))
	if err := DecodeJSON(w, rDup, 1024, &dst); !errors.Is(err, ErrInvalidJSON) || !errors.Is(err, jsonx.ErrDuplicateKey) {
		t.Fatalf("duplicate key err = %v, want ErrInvalidJSON+jsonx.ErrDuplicateKey", err)
	}
	rSurr := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":"\uD800"}`))
	if err := DecodeJSON(w, rSurr, 1024, &dst); !errors.Is(err, ErrInvalidJSON) || !errors.Is(err, jsonx.ErrInvalidUTF8) {
		t.Fatalf("surrogate err = %v, want ErrInvalidJSON+jsonx.ErrInvalidUTF8", err)
	}
	// WithAllowUnknownFields and WithJSONOptions customize policy cleanly.
	rExtra := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":9,"extra":1}`))
	if err := DecodeJSON(w, rExtra, 1024, &dst, WithAllowUnknownFields()); err != nil || dst.A != 9 {
		t.Fatalf("WithAllowUnknownFields = (%v, %d)", err, dst.A)
	}
	rFold := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1,"A":2}`))
	if err := DecodeJSON(w, rFold, 1024, &dst, WithJSONOptions(jsonx.Options{
		RequireObject: true,
		DuplicateKeys: jsonx.StructFold,
	})); !errors.Is(err, jsonx.ErrDuplicateKey) {
		t.Fatalf("StructFold err = %v, want jsonx.ErrDuplicateKey", err)
	}
}

type countBody struct {
	io.Reader
	read int
}

func (b *countBody) Read(p []byte) (int, error) { n, e := b.Reader.Read(p); b.read += n; return n, e }
func (*countBody) Close() error                 { return nil }

func TestDecodeKnownAndActualBodyLimits(t *testing.T) {
	for _, optional := range []bool{false, true} {
		decode := DecodeJSON
		if optional {
			decode = DecodeOptionalJSON
		}
		body := &countBody{Reader: strings.NewReader("!" + strings.Repeat("x", 2048))}
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Body = body
		r.ContentLength = 2049
		var dst map[string]any
		if err := decode(httptest.NewRecorder(), r, 8, &dst); !errors.Is(err, ErrBodyTooLarge) || body.read != 0 {
			t.Fatal("known oversized body not rejected before decoding", err, body.read)
		}
		body = &countBody{Reader: strings.NewReader(`{"k":"` + strings.Repeat("x", 128) + `"}`)}
		r = httptest.NewRequest(http.MethodPost, "/", nil)
		r.Body = body
		r.ContentLength = -1
		if err := decode(httptest.NewRecorder(), r, 8, &dst); !errors.Is(err, ErrBodyTooLarge) || body.read > 9 {
			t.Fatal("actual streamed body cap weakened", err, body.read)
		}
		r = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"k":1}`))
		if err := decode(httptest.NewRecorder(), r, 7, &dst); err != nil {
			t.Fatal("exact byte boundary rejected", err)
		}
	}
}
