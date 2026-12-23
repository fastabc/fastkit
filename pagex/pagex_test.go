package pagex

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/fastabc/fastkit/cryptox"
)

func TestPageAndQueryValidation(t *testing.T) {
	p := NewPage[int](nil)
	raw, _ := json.Marshal(p)
	if string(raw) != `{"items":[]}` {
		t.Fatalf("NewPage(nil) JSON = %s, want {\"items\":[]}", raw)
	}
	r := httptest.NewRequest(http.MethodGet, "/items?limit=10&page=3", nil)
	q, err := ParseQuery(r, Policy{Modes: ModeOffset | ModeNumber})
	if err != nil || q.Limit != 10 || q.Page != 3 || q.Offset != 20 {
		t.Fatalf("ParseQuery = (%+v, %v)", q, err)
	}
	rBad := httptest.NewRequest(http.MethodGet, "/items?offset=0&page=2", nil)
	if _, err := ParseQuery(rBad, Policy{Modes: ModeOffset | ModeNumber}); !errors.Is(err, ErrInvalidPageQuery) {
		t.Fatalf("expected conflict error, got %v", err)
	}
}

func TestSignedCursorCodec(t *testing.T) {
	ring, err := cryptox.NewTokenRing("c1", bytes.Repeat([]byte{7}, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	codec := NewCursorCodec(ring, "jobs-list")
	codec.now = func() time.Time { return now }

	tok, err := codec.Encode([]byte("row:42"), []byte("scope:alpha"), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	got, err := codec.Decode(tok, []byte("scope:alpha"))
	if err != nil || string(got) != "row:42" {
		t.Fatalf("Decode = (%q, %v)", got, err)
	}
	if _, err := codec.Decode(tok, []byte("scope:beta")); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("wrong binding err = %v, want ErrInvalidCursor", err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := codec.Decode(tok, []byte("scope:alpha")); !errors.Is(err, ErrExpiredCursor) {
		t.Fatalf("expired err = %v, want ErrExpiredCursor", err)
	}
}
