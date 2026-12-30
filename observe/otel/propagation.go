package otel

import (
	"context"
	"net/http"

	"github.com/fastabc/fastkit/observe/internal/nilcheck"
	fktrace "github.com/fastabc/fastkit/observe/trace"
	"go.opentelemetry.io/otel/propagation"
)

// level1Propagator deliberately shares wire validation with the root trace
// leaf. The official SDK may implement a newer W3C level; letting it parse or
// render these headers separately would change FastKit's published contract.
type level1Propagator struct{}

const (
	parentKey = "traceparent"
	stateKey  = "tracestate"
)

func (level1Propagator) Fields() []string { return []string{parentKey, stateKey} }

func (level1Propagator) Extract(ctx context.Context, c propagation.TextMapCarrier) context.Context {
	if nilcheck.Missing(c) {
		return ctx
	}
	h := http.Header{
		fktrace.ParentHeader: carrierValues(c, parentKey),
		fktrace.StateHeader:  carrierValues(c, stateKey),
	}
	tc, ok := fktrace.Extract(h)
	if !ok {
		return ctx
	}
	return ContextWithTraceContext(ctx, tc)
}

func carrierValues(c propagation.TextMapCarrier, key string) []string {
	if multi, ok := c.(propagation.ValuesGetter); ok {
		return multi.Values(key)
	}
	if s := c.Get(key); s != "" {
		return []string{s}
	}
	return nil
}

func (level1Propagator) Inject(ctx context.Context, c propagation.TextMapCarrier) {
	if nilcheck.Missing(c) {
		return
	}
	tc, ok := CurrentTraceContext(ctx)
	if !ok {
		return
	}
	c.Set(parentKey, tc.TraceParent())
	if state := tc.TraceState(); state != "" {
		c.Set(stateKey, state)
		return
	}
	// Never forward stale vendor state from a reused carrier. Standard carrier
	// types support deletion; the generic interface exposes only Set.
	switch v := c.(type) {
	case propagation.HeaderCarrier:
		http.Header(v).Del(fktrace.StateHeader)
	case propagation.MapCarrier:
		delete(v, stateKey)
	default:
		if len(carrierValues(c, stateKey)) != 0 {
			c.Set(stateKey, "")
		}
	}
}
