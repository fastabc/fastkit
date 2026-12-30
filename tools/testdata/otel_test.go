package consumer

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastabc/fastkit/observe"
	"github.com/fastabc/fastkit/observe/otel"
)

func TestOptionalOTelConsumer(t *testing.T) {
	var metrics, traces atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "unexpected method", http.StatusBadRequest)
			return
		}
		var body io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			reader, err := gzip.NewReader(body)
			if err != nil {
				http.Error(w, "invalid gzip", http.StatusBadRequest)
				return
			}
			defer reader.Close()
			body = reader
		}
		data, err := io.ReadAll(io.LimitReader(body, 1<<20))
		if err != nil {
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/v1/metrics":
			if bytes.Contains(data, []byte("fixture_completed_total")) {
				metrics.Store(true)
			}
		case "/v1/traces":
			if bytes.Contains(data, []byte("fixture-span")) {
				traces.Store(true)
			}
		default:
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	r := observe.NewRegistry()
	completed, err := r.Counter("fixture_completed_total", "Completed work.")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rt, err := otel.New(ctx, otel.Config{
		Endpoint: srv.URL, ServiceName: "fixture", HTTPClient: srv.Client(),
		Source: r, Metrics: true, Traces: true,
		Interval: time.Minute, Timeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = rt.Shutdown(cleanupCtx)
	}()
	completed.Inc()
	_, span := rt.TracerProvider().Tracer("fixture").Start(ctx, "fixture-span")
	span.End()
	if err := rt.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	if !metrics.Load() || !traces.Load() {
		t.Fatalf("exported metrics=%t traces=%t; expected both OTLP/HTTP signals", metrics.Load(), traces.Load())
	}
	if err := rt.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}
