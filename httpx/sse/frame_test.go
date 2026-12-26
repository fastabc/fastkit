package sse_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fastabc/fastkit/httpx/sse"
)

func TestWireFrame(t *testing.T) {
	tests := []struct{ id, event, payload, wire string }{
		{"", "", "null", "data: null\n\n"},
		{"42", "", " false ", "id: 42\ndata: false\n\n"},
		{"", "resync", "{\r\n \"ok\": true\n}", "event: resync\ndata: {\"ok\":true}\n\n"},
		{"7", "状态", `{"log": "✓\r\n", "n": 9007199254740993}`, "id: 7\nevent: 状态\ndata: {\"log\":\"✓\\r\\n\",\"n\":9007199254740993}\n\n"},
	}
	for _, tc := range tests {
		var b bytes.Buffer
		if err := sse.WriteJSON(&b, tc.id, tc.event, json.RawMessage(tc.payload)); err != nil || b.String() != tc.wire {
			t.Errorf("got %q, %v; want %q", b.String(), err, tc.wire)
		}
	}
}

func TestRejectInvalidBeforeWrite(t *testing.T) {
	for _, tc := range []struct{ id, event, payload string }{
		{"a\rb", "", "1"}, {"", "x\ny", "1"}, {"a\x00b", "", "1"}, {"", "\xff", "1"},
		{"", "", "\"\xff\""}, {"", "", ""}, {"", "", "{}{}"}, {"", "", " { invalid }"},
		{"", "", strings.Repeat(" ", sse.MaxFrameBytes) + "1"}, {"", strings.Repeat("a", sse.MaxFrameBytes), "1"},
	} {
		var b bytes.Buffer
		if err := sse.WriteJSON(&b, tc.id, tc.event, json.RawMessage(tc.payload)); err == nil || b.Len() != 0 {
			t.Fatal("invalid input produced an event or no error")
		}
	}
	// Exactly the documented input bound is permitted; one more byte is not.
	data := []byte(`"` + strings.Repeat("a", sse.MaxFrameBytes-len("data: \"\"\n\n")) + `"`)
	if err := sse.WriteJSON(io.Discard, "", "", data); err != nil {
		t.Fatal(err)
	}
	if err := sse.WriteJSON(io.Discard, "", "", append(data, ' ')); !errors.Is(err, sse.ErrFrameTooLarge) {
		t.Fatalf("oversized frame err = %v, want sse.ErrFrameTooLarge", err)
	}
	if err := sse.WriteJSON(io.Discard, "bad\nid", "", []byte("1")); !errors.Is(err, sse.ErrInvalidFrame) {
		t.Fatalf("invalid id err = %v, want sse.ErrInvalidFrame", err)
	}
}

type writerFunc func([]byte) (int, error)

func (fn writerFunc) Write(p []byte) (int, error) { return fn(p) }

func TestBrokenWrite(t *testing.T) {
	for _, tt := range []struct {
		writer writerFunc
		want   error
	}{
		{func(p []byte) (int, error) { return len(p) - 1, nil }, io.ErrShortWrite},
		{func([]byte) (int, error) { return 1, io.ErrClosedPipe }, io.ErrClosedPipe},
		{func([]byte) (int, error) { return 0, context.Canceled }, context.Canceled},
	} {
		if err := sse.WriteJSON(tt.writer, "", "", []byte("true")); !errors.Is(err, tt.want) {
			t.Fatalf("got %v, want %v", err, tt.want)
		}
	}
}

func TestHTTPFrameArrivesBeforeDisconnect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if err := sse.WriteJSON(w, "91", "node.updated", []byte(`{"phase":"ready"}`)); err != nil {
			t.Error(err)
			return
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	reader := bufio.NewReader(res.Body)
	for _, want := range []string{"id: 91\n", "event: node.updated\n", "data: {\"phase\":\"ready\"}\n", "\n"} {
		if got, err := reader.ReadString('\n'); err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
}
