package pagex

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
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
	if _, err := ParseValues(url.Values{}, Policy{DefaultLimit: 50, MaxLimit: 10}); !errors.Is(err, ErrInvalidPolicy) {
		t.Fatalf("invalid policy err = %v, want ErrInvalidPolicy", err)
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

func TestPageOffsetRange(t *testing.T) {
	for _, mode := range []Mode{ModeOffset, ModeNumber} {
		policy := Policy{Modes: mode, DefaultLimit: 2, MaxLimit: 2}
		values := make(url.Values)
		if mode == ModeOffset {
			values.Set("offset", strconv.Itoa(math.MaxInt-1))
		} else {
			// The page-to-offset multiplication fits, but adding the
			// limit does not. A caller must be able to safely add them.
			values.Set("page", strconv.Itoa(math.MaxInt/2+1))
		}
		if _, err := ParseValues(values, policy); !errors.Is(err, ErrInvalidPageQuery) {
			t.Errorf("overflowed page bound accepted for mode %d: %v", mode, err)
		}
	}
	q, err := ParseValues(url.Values{"offset": {strconv.Itoa(math.MaxInt - 2)}}, Policy{DefaultLimit: 2})
	if err != nil || q.Offset+q.Limit != math.MaxInt {
		t.Fatalf("largest valid end offset rejected: %+v %v", q, err)
	}
}

func TestCursorFormatAndExpiryBoundary(t *testing.T) {
	var nilCodec *CursorCodec
	// Nil receiver has always selected unsigned cursor mode. A TTL must
	// not change that contract or dereference the nil configuration.
	t.Run("nil unsigned codec", func(t *testing.T) {
		token, err := nilCodec.Encode([]byte("row"), nil, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := nilCodec.Decode(token, nil); err != nil || string(got) != "row" {
			t.Fatal("nil unsigned codec did not round-trip", err)
		}
	})
	codec := NewCursorCodec(nil, "")
	now := time.Unix(1000, 0)
	codec.now = func() time.Time { return now }
	if _, err := codec.Encode([]byte("row"), nil, -time.Second); err == nil {
		t.Error("negative TTL silently disabled expiry")
	}
	token, err := codec.Encode([]byte("row"), nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, malformed := range []string{
		token + "~ignored",
		token + "~",
		token[:2] + "\n" + token[2:],
	} {
		if _, err := codec.Decode(malformed, nil); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("malformed unsigned cursor accepted: %v", err)
		}
	}
	raw := make([]byte, 8)
	binary.BigEndian.PutUint64(raw, math.MaxUint64)
	if _, err := codec.Decode(base64.RawURLEncoding.EncodeToString(raw), nil); !errors.Is(err, ErrInvalidCursor) {
		t.Errorf("negative expiry accepted as nonexpiring: %v", err)
	}
	now = now.Add(time.Second)
	if _, err := codec.Decode(token, nil); !errors.Is(err, ErrExpiredCursor) {
		t.Errorf("cursor usable at expiration instant: %v", err)
	}
}
