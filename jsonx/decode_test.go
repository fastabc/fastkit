package jsonx_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"reflect"
	"runtime/debug"
	"strings"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"

	"github.com/fastabc/fastkit/jsonx"
)

var strict = jsonx.Options{RequireObject: true, RejectNull: true, MaxDepth: 32, DuplicateKeys: jsonx.StructFold, DisallowUnknownFields: true}

type config struct {
	Scope  string            `json:"scope"`
	Nested *nested           `json:"nested,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
	Rows   []nested          `json:"rows,omitempty"`
	ByName map[string]nested `json:"by_name,omitempty"`
	Other  any               `json:"other,omitempty"`
	Raw    json.RawMessage   `json:"raw,omitempty"`
}

type nested struct {
	Key    string            `json:"key"`
	Labels map[string]string `json:"labels,omitempty"`
}

func TestStrictStructureAndTypedDecode(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		want        error
	}{
		{"ordinary", `{"scope":"root","nested":{"key":"ok"}}`, nil},
		{"single folded name", `{"ſcope":"root"}`, nil},
		{"duplicate identical", `{"scope":"one","scope":"two"}`, jsonx.ErrDuplicateKey},
		{"duplicate ascii", `{"scope":"one","SCOPE":"two"}`, jsonx.ErrDuplicateKey},
		{"duplicate simple fold", `{"scope":"one","ſcope":"two"}`, jsonx.ErrDuplicateKey},
		{"duplicate escaped", `{"scope":"one","\u017fcope":"two"}`, jsonx.ErrDuplicateKey},
		{"duplicate escaped exact", `{"scope":"one","sco\u0070e":"two"}`, jsonx.ErrDuplicateKey},
		{"duplicate nested struct", `{"nested":{"Key":"one","\u212aey":"two"}}`, jsonx.ErrDuplicateKey},
		{"duplicate struct array", `{"rows":[{"key":"one","KEY":"two"}]}`, jsonx.ErrDuplicateKey},
		{"struct in map", `{"by_name":{"a":{"key":"one","KEY":"two"}}}`, jsonx.ErrDuplicateKey},
		{"case sensitive map keys", `{"labels":{"S":"one","s":"two","ſ":"three"}}`, nil},
		{"nested map case sensitive", `{"nested":{"labels":{"I":"one","i":"two"}}}`, nil},
		{"case sensitive map values", `{"by_name":{"A":{"key":"one"},"a":{"key":"two"}}}`, nil},
		{"duplicate exact in map", `{"labels":{"s":"one","\u0073":"two"}}`, jsonx.ErrDuplicateKey},
		{"untyped object exact", `{"other":{"K":"one","k":"two"}}`, nil},
		{"untyped nested duplicate", `{"other":{"nested":[{"one":1,"one":2}]}}`, jsonx.ErrDuplicateKey},
		{"raw object exact", `{"raw":{"S":"one","s":"two"}}`, nil},
		{"raw nested duplicate", `{"raw":[{"a":0,"a":1}]}`, jsonx.ErrDuplicateKey},
		{"top-level null", `null`, jsonx.ErrNull},
		{"nested null", `{"nested":null}`, nil},
		{"top-level array", `[]`, jsonx.ErrObjectRequired},
		{"top-level scalar", `1`, jsonx.ErrObjectRequired},
		{"blank input", " \t\r\n", jsonx.ErrEmpty},
		{"trailing document", `{} {}`, jsonx.ErrTrailingData},
		{"trailing malformed", `{} !!!`, jsonx.ErrTrailingData},
		{"trailing null", `{} null`, jsonx.ErrTrailingData},
		{"malformed", `{"scope":}`, jsonx.ErrInvalidJSON},
		{"missing closure", `{"scope":"one"`, jsonx.ErrInvalidJSON},
		{"unknown field", `{"private-api-key-fixture":"UNPRINTABLE-SECRET"}`, jsonx.ErrUnknownField},
		{"wrong type", `{"scope":{"secret":"UNPRINTABLE-SECRET"}}`, jsonx.ErrInvalidValue},
		{"invalid UTF8", "{\"scope\":\"\xff\"}", jsonx.ErrInvalidUTF8},
		{"single high surrogate escape", `{"scope":"\uD800"}`, jsonx.ErrInvalidUTF8},
		{"single low surrogate escape", `{"scope":"\uDC00"}`, jsonx.ErrInvalidUTF8},
		{"valid surrogate pair", `{"scope":"\uD83D\uDE00"}`, nil},
		{"escaped backslash not surrogate", `{"scope":"\\uD800"}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dst config
			err := jsonx.DecodeBytes([]byte(tc.input), 4096, &dst, strict)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err=%v, want %v", err, tc.want)
			}
			if err != nil && (strings.Contains(err.Error(), "UNPRINTABLE-SECRET") || strings.Contains(err.Error(), "private-api-key-fixture")) {
				t.Fatal("error contains input data")
			}
			if err == nil {
				var expected config
				if stdErr := json.Unmarshal([]byte(tc.input), &expected); stdErr != nil || !reflect.DeepEqual(dst, expected) {
					t.Fatal("valid input does not match encoding/json typed decode", stdErr)
				}
			}
		})
	}
}

func TestActualEncodingJSONCollisionAndModeSelection(t *testing.T) {
	const input = `{"scope":"first","ſcope":"overwritten"}`
	var dst config
	if err := json.Unmarshal([]byte(input), &dst); err != nil || dst.Scope != "overwritten" {
		t.Fatalf("fixture no longer reproduces encoding/json overwrite: err=%v", err)
	}
	if err := jsonx.DecodeBytes([]byte(input), 4096, &dst, strict); !errors.Is(err, jsonx.ErrDuplicateKey) || dst.Scope != "overwritten" {
		t.Fatal("strict parser did not reject before mutating destination")
	}
	if err := jsonx.DecodeBytes([]byte(input), 4096, &dst, jsonx.Options{}); err != nil {
		t.Fatal("exact mode must not reinterpret case-sensitive keys", err)
	}
	if err := jsonx.DecodeBytes([]byte(`{"scope":"first","scope":"second"}`), 4096, &dst, jsonx.Options{DuplicateKeys: jsonx.AllowDuplicates}); err != nil || dst.Scope != "second" {
		t.Fatal("explicit allow-duplicates policy", err)
	}
	var m map[string]int
	if err := jsonx.DecodeBytes([]byte(`{"s":1,"S":2,"ſ":3}`), 4096, &m, strict); err != nil || len(m) != 3 {
		t.Fatal("map keys must stay exact in StructFold mode", err)
	}
	var a any
	if err := jsonx.DecodeBytes([]byte(`null`), 4, &a, jsonx.Options{}); err != nil || a != nil {
		t.Fatal("top-level null permitted by explicit policy", err)
	}
}

// Test embedded/tagged field schema routing and opaque custom decoders. The
// inner maps use exact keys, but ordinary nested structs reject folded keys.
type Embedded struct {
	Labels map[string]int `json:"labels"`
	Nested nested         `json:"payload"`
}
type embeddedFixture struct {
	*Embedded
	Tagged  nested `json:"changed-name"`
	Ignored nested `json:"-"`
}

type custom struct{ Value map[string]int }

func (c *custom) UnmarshalJSON(v []byte) error { return json.Unmarshal(v, &c.Value) }

type failCustom struct{}

func (*failCustom) UnmarshalJSON([]byte) error {
	return errors.New("private fixture secret never print")
}

func TestStructSchemaAndCustomDecoder(t *testing.T) {
	var dst embeddedFixture
	if err := jsonx.DecodeBytes([]byte(`{"LABELS":{"S":1,"s":2},"payload":{"key":"x"},"changed-name":{"key":"y"}}`), 4096, &dst, strict); err != nil || len(dst.Labels) != 2 || dst.Tagged.Key != "y" {
		t.Fatal("embedded map/struct/tag resolution", err)
	}
	for _, input := range []string{`{"PAYLOAD":{"key":"x","KEY":"y"}}`, `{"changed-name":{"key":"x","KEY":"y"}}`} {
		if err := jsonx.DecodeBytes([]byte(input), 4096, &dst, strict); !errors.Is(err, jsonx.ErrDuplicateKey) {
			t.Fatal("embedded/tagged ordinary struct not folded", err)
		}
	}
	var c struct {
		Custom custom `json:"custom"`
	}
	if err := jsonx.DecodeBytes([]byte(`{"custom":{"s":1,"S":2}}`), 4096, &c, strict); err != nil || len(c.Custom.Value) != 2 {
		t.Fatal("custom decoder must preserve exact object keys", err)
	}
	if err := jsonx.DecodeBytes([]byte(`{"custom":{"s":1,"s":2}}`), 4096, &c, strict); !errors.Is(err, jsonx.ErrDuplicateKey) {
		t.Fatal("opaque exact duplicates must still be rejected", err)
	}
	var failed failCustom
	if err := jsonx.DecodeBytes([]byte(`{}`), 4096, &failed, strict); !errors.Is(err, jsonx.ErrInvalidValue) || strings.Contains(err.Error(), "private fixture") {
		t.Fatal("custom unmarshaler error not sanitized", err)
	}
	// A pre-populated interface holding a non-nil pointer is decoded into
	// that concrete target by encoding/json, not into map[string]any.
	var ptr any = &config{}
	if err := jsonx.DecodeBytes([]byte(`{"scope":"one","ſcope":"two"}`), 4096, &ptr, strict); !errors.Is(err, jsonx.ErrDuplicateKey) {
		t.Fatal("folded duplicate bypass through interface destination", err)
	}
	ptr = &map[string]int{}
	if err := jsonx.DecodeBytes([]byte(`{"s":1,"S":2}`), 4096, &ptr, strict); err != nil {
		t.Fatal("interface map must remain exact", err)
	}
	reused := []any{&nested{}}
	if err := jsonx.DecodeBytes([]byte(`[{"key":"one","KEY":"two"}]`), 4096, &reused, jsonx.Options{DuplicateKeys: jsonx.StructFold}); !errors.Is(err, jsonx.ErrDuplicateKey) {
		t.Fatal("reused slice interface bypass", err)
	}
}

func TestLongAndCyclicDestinationPointers(t *testing.T) {
	typ := reflect.TypeFor[config]()
	for i := 0; i < 160; i++ {
		typ = reflect.PointerTo(typ)
	}
	dst := reflect.New(typ).Interface()
	if err := jsonx.DecodeBytes([]byte(`{"scope":"one","ſcope":"two"}`), 4096, dst, strict); !errors.Is(err, jsonx.ErrDuplicateKey) {
		t.Fatal("long pointer chain lost strict struct policy", err)
	}
	if err := jsonx.DecodeBytes([]byte(`{"scope":"one"}`), 4096, dst, strict); err != nil {
		t.Fatal("valid long pointer chain rejected", err)
	}
	var cycle any
	cycle = &cycle
	if err := jsonx.DecodeBytes([]byte(`{"scope":"one"}`), 4096, &cycle, strict); !errors.Is(err, jsonx.ErrInvalidDestination) {
		t.Fatal("cyclic interface destination was not rejected", err)
	}
}

func TestDepthLimitsAndCompleteReads(t *testing.T) {
	opts := jsonx.Options{MaxDepth: 2, DuplicateKeys: jsonx.Exact}
	for _, tc := range []struct {
		input string
		want  error
	}{
		{`1`, nil}, {`{"a":[1]}`, nil}, {`[{"a":[1]}]`, jsonx.ErrDepth},
		{`{"a":{"b":{}}}`, jsonx.ErrDepth}, {strings.Repeat("[", 100) + strings.Repeat("]", 100), jsonx.ErrDepth},
	} {
		var dst any
		if err := jsonx.DecodeBytes([]byte(tc.input), 4096, &dst, opts); !errors.Is(err, tc.want) {
			t.Fatalf("depth=%v, want %v", err, tc.want)
		}
	}
	var dst any
	deep := strings.Repeat("[", jsonx.DefaultMaxDepth+1) + strings.Repeat("]", jsonx.DefaultMaxDepth+1)
	if err := jsonx.DecodeBytes([]byte(deep), 4096, &dst, jsonx.Options{}); !errors.Is(err, jsonx.ErrDepth) {
		t.Fatal("default depth not enforced", err)
	}
	for _, tc := range []struct {
		input string
		max   int64
		want  error
	}{
		{`{}`, 2, nil}, {`{}`, 1, jsonx.ErrTooLarge}, {`{} `, 2, jsonx.ErrTooLarge},
		{`{} `, 3, nil}, {`{}`, 0, jsonx.ErrTooLarge}, {``, 0, jsonx.ErrEmpty}, {`{}`, -1, jsonx.ErrInvalidLimit},
		{`{}`, math.MaxInt64, nil}, {`{} {} `, 6, jsonx.ErrTrailingData},
	} {
		if err := jsonx.DecodeOne(iotest.OneByteReader(strings.NewReader(tc.input)), tc.max, &dst, jsonx.Options{}); !errors.Is(err, tc.want) {
			t.Fatalf("reader limit %d: got %v want %v", tc.max, err, tc.want)
		}
		if err := jsonx.DecodeBytes([]byte(tc.input), tc.max, &dst, jsonx.Options{}); !errors.Is(err, tc.want) {
			t.Fatalf("byte limit %d: got %v want %v", tc.max, err, tc.want)
		}
	}
	for _, opts := range []jsonx.Options{{MaxDepth: -1}, {MaxDepth: math.MaxInt}, {DuplicateKeys: 99}} {
		if err := jsonx.DecodeBytes([]byte(`{}`), 2, &dst, opts); !errors.Is(err, jsonx.ErrInvalidOptions) {
			t.Fatal("invalid policy accepted", err)
		}
	}
	var ptr *int
	for _, invalid := range []any{nil, 3, ptr} {
		if err := jsonx.DecodeBytes([]byte(`1`), 1, invalid, jsonx.Options{}); !errors.Is(err, jsonx.ErrInvalidDestination) {
			t.Fatal("invalid destination accepted", err)
		}
	}
	reader := io.MultiReader(strings.NewReader(`{}`), iotest.ErrReader(errors.New("fixture-secret-reader")))
	if err := jsonx.DecodeOne(reader, 2, &dst, jsonx.Options{}); !errors.Is(err, jsonx.ErrRead) || strings.Contains(err.Error(), "fixture-secret") {
		t.Fatal("reader error leaks data or accepted incomplete input", err)
	}
	counting := &countReader{Reader: strings.NewReader(strings.Repeat(" ", 10<<10))}
	if err := jsonx.DecodeOne(counting, 8, &dst, jsonx.Options{}); !errors.Is(err, jsonx.ErrTooLarge) || counting.n != 9 {
		t.Fatal("reader consumed more than limit plus one", counting.n, err)
	}
}

type countReader struct {
	io.Reader
	n int
}

func (r *countReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.n += n
	return n, err
}

func FuzzStrictDecode(f *testing.F) {
	for _, input := range []string{`{}`, `{"scope":"one","ſcope":"two"}`, `{"labels":{"A":"x","a":"y"}}`, `{"nested":{"key":"x"}}`, `{"raw":"\uD800"}`, `{} []`, `{"other":[1,2,3]}`} {
		f.Add([]byte(input))
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		var dst, expected config
		if err := jsonx.DecodeBytes(input, 4096, &dst, strict); err == nil {
			if !utf8.Valid(input) || !json.Valid(input) || json.Unmarshal(input, &expected) != nil || !reflect.DeepEqual(dst, expected) {
				t.Fatal("accepted malformed input or changed typed semantics")
			}
		}
	})
}

func BenchmarkDecode(b *testing.B) {
	input := []byte(`{"scope":"root","nested":{"key":"value","labels":{"A":"x","a":"y"}},"rows":[{"key":"job"},{"key":"other"}],"labels":{"region":"us"}}`)
	for _, tc := range []struct {
		name   string
		decode func(*config) error
	}{
		{"stdlib", func(dst *config) error { return json.Unmarshal(input, dst) }},
		{"exact", func(dst *config) error {
			return jsonx.DecodeBytes(input, 4096, dst, jsonx.Options{RequireObject: true, RejectNull: true, DisallowUnknownFields: true})
		}},
		{"struct-fold", func(dst *config) error { return jsonx.DecodeBytes(input, 4096, dst, strict) }},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(input)))
			for i := 0; i < b.N; i++ {
				var dst config
				if err := tc.decode(&dst); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// A caller-owned initialized interface can contain a cycle of more than one
// pointer. encoding/json's self-pointer check does not prevent such a loop
// when the input is a scalar; isolate the fixture so a regression is bounded.
func TestCyclicScalarDestinations(t *testing.T) {
	if os.Getenv("FASTKIT_JSON_CYCLE_TEST_CHILD") == "1" {
		debug.SetMaxStack(16 << 20)
		for _, mode := range []jsonx.KeyMode{jsonx.Exact, jsonx.StructFold, jsonx.AllowDuplicates} {
			for _, input := range []string{"1", "\"text\""} {
				var a, b any
				a, b = &b, &a
				opts := jsonx.Options{DuplicateKeys: mode}
				if err := jsonx.DecodeBytes([]byte(input), 4096, &a, opts); !errors.Is(err, jsonx.ErrInvalidDestination) {
					t.Fatalf("cyclic scalar not rejected in mode %d: %v", mode, err)
				}
				dst := struct{ V any }{V: &a}
				if err := jsonx.DecodeBytes([]byte("{\"V\":"+input+"}"), 4096, &dst, opts); !errors.Is(err, jsonx.ErrInvalidDestination) {
					t.Fatalf("cyclic nested scalar not rejected in mode %d: %v", mode, err)
				}
				rows := []any{&a}
				if err := jsonx.DecodeBytes([]byte("["+input+"]"), 4096, &rows, opts); !errors.Is(err, jsonx.ErrInvalidDestination) {
					t.Fatalf("cyclic slice scalar not rejected in mode %d: %v", mode, err)
				}
			}
		}
		checkNilRecursivePointerSchema(t)
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCyclicScalarDestinations$")
	cmd.Env = append(os.Environ(), "FASTKIT_JSON_CYCLE_TEST_CHILD=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cyclic destination child failed: %v (%v) %s", err, ctx.Err(), out)
	}
}

type recursivePointer *recursivePointer

func checkNilRecursivePointerSchema(t *testing.T) {
	for _, mode := range []jsonx.KeyMode{jsonx.Exact, jsonx.StructFold, jsonx.AllowDuplicates} {
		dst := struct{ Recursive recursivePointer }{}
		err := jsonx.DecodeBytes([]byte(`{"Recursive":1}`), 4096, &dst, jsonx.Options{DuplicateKeys: mode})
		if !errors.Is(err, jsonx.ErrInvalidDestination) {
			t.Fatalf("recursive zero pointer schema accepted in mode %d: %v", mode, err)
		}
	}
}

func TestStrictObjectPreset(t *testing.T) {
	type object struct{ Labels map[string]int }
	for _, tc := range []struct {
		depth int
		input string
		want  error
	}{
		{0, `{"Labels":{"a":1,"A":2}}`, nil},
		{0, "null", jsonx.ErrNull}, {0, "[]", jsonx.ErrObjectRequired},
		{0, `{"Labels":{},"labels":{}}`, jsonx.ErrDuplicateKey},
		{0, `{"other":42}`, jsonx.ErrUnknownField}, {1, `{"Labels":{}}`, jsonx.ErrDepth},
		{-1, "{}", jsonx.ErrInvalidOptions},
	} {
		var got object
		err := jsonx.DecodeBytes([]byte(tc.input), 100, &got, jsonx.StrictObject(tc.depth))
		if !errors.Is(err, tc.want) {
			t.Errorf("%d %s: %v, want %v", tc.depth, tc.input, err, tc.want)
		}
	}
}
