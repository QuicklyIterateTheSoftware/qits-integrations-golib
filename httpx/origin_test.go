package httpx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// javaOrigin is the origin a Java service started the chain under; the Go hop
// receives it beside a traceparent of a different trace.
const javaOrigin = "0af7651916cd43dd8448eb211c80319c"

// hop is a Go service called by a plain service client: it records what its
// middleware decided and calls down with the request's context, returning the
// headers the downstream saw.
func hop(t *testing.T, in http.Header) (Incoming, http.Header) {
	t.Helper()
	return hopAs(t, serviceClient, in)
}

// hopAs is hop with the caller check auth would make (a wrap around the
// handler), or none for an anonymous route.
func hopAs(t *testing.T, caller func(http.Handler) http.Handler, in http.Header) (Incoming, http.Header) {
	t.Helper()
	var downstream http.Header
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { downstream = r.Header.Clone() }))
	defer down.Close()
	var seen Incoming
	svc := httptest.NewServer(Middleware(caller(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = From(r.Context())
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, down.URL, nil)
		res, err := NewClient(nil).Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		res.Body.Close()
	}))))
	defer svc.Close()
	req, _ := http.NewRequest(http.MethodGet, svc.URL, nil)
	for k, v := range in {
		req.Header[k] = v
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return seen, downstream
}

// TestAJavaChainsOriginPassesThroughAGoHop is qits-3405: the origin a Java
// service sent wins over the traceparent's trace id, so qits-toggles freezes
// the chain once.
func TestAJavaChainsOriginPassesThroughAGoHop(t *testing.T) {
	seen, down := hop(t, http.Header{"Traceparent": {traceparent}, HeaderOrigin: {javaOrigin}})
	if seen.OriginTraceID != javaOrigin {
		t.Fatalf("incoming origin = %q, want %q", seen.OriginTraceID, javaOrigin)
	}
	if got := down.Get(HeaderOrigin); got != javaOrigin {
		t.Fatalf("downstream origin = %q, want %q", got, javaOrigin)
	}
	if got := down.Get("Traceparent"); got != traceparent {
		t.Fatalf("downstream traceparent = %q, want it unchanged", got)
	}
}

func TestWithoutAnOriginTheRequestsTraceStartsTheChain(t *testing.T) {
	for _, bad := range []string{"", "4BF92F3577B34DA6A3CE929D0E0E4736", invalidTraceID, "abc", javaOrigin + "0", javaOrigin[:31] + "g"} {
		h := http.Header{"Traceparent": {traceparent}}
		if bad != "" {
			h.Set(HeaderOrigin, bad)
		}
		seen, down := hop(t, h)
		if seen.OriginTraceID != traceID || down.Get(HeaderOrigin) != traceID {
			t.Fatalf("header %q: incoming %q, downstream %q, want %q", bad, seen.OriginTraceID, down.Get(HeaderOrigin), traceID)
		}
	}
}

func TestWithoutAnyTraceARandomOriginStartsTheChain(t *testing.T) {
	first, down := hop(t, nil)
	second, _ := hop(t, nil)
	if parseOrigin(first.OriginTraceID) == "" || first.OriginTraceID == second.OriginTraceID {
		t.Fatalf("origins %q and %q", first.OriginTraceID, second.OriginTraceID)
	}
	if down.Get(HeaderOrigin) != first.OriginTraceID {
		t.Fatalf("downstream origin = %q, want %q", down.Get(HeaderOrigin), first.OriginTraceID)
	}
}

func TestOutgoingOriginOutsideARequest(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Values(HeaderOrigin)
	}))
	defer srv.Close()
	send := func(ctx context.Context, explicit string) []string {
		t.Helper()
		got = nil
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		if explicit != "" {
			req.Header.Set(HeaderOrigin, explicit)
		}
		res, err := NewClient(nil).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return got
	}

	if v := send(context.Background(), ""); len(v) != 0 {
		t.Fatalf("no chain, no span: sent %q", v)
	}
	if v := send(WithOrigin(context.Background(), javaOrigin), ""); len(v) != 1 || v[0] != javaOrigin {
		t.Fatalf("WithOrigin: sent %q", v)
	}
	if v := send(WithOrigin(context.Background(), "nope"), ""); len(v) != 0 {
		t.Fatalf("malformed WithOrigin: sent %q", v)
	}
	tid, _ := trace.TraceIDFromHex(traceID)
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	spanCtx := trace.ContextWithSpanContext(context.Background(),
		trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled}))
	if v := send(spanCtx, ""); len(v) != 1 || v[0] != traceID {
		t.Fatalf("span only: sent %q, want %q", v, traceID)
	}
	if v := send(WithOrigin(spanCtx, javaOrigin), "11111111111111111111111111111111"); len(v) != 1 || v[0] != "11111111111111111111111111111111" {
		t.Fatalf("explicit header: sent %q", v)
	}
}

func TestTheServerSpanRecordsTheOrigin(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp)))
	t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("traceparent", traceparent)
	r.Header.Set(HeaderOrigin, javaOrigin)
	Middleware(serviceClient(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))).ServeHTTP(httptest.NewRecorder(), r)

	spans := exp.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("spans: %d", len(spans))
	}
	if got := spans[0].SpanContext.TraceID().String(); got != traceID {
		t.Fatalf("span trace %q: the origin must not replace the trace", got)
	}
	for _, kv := range spans[0].Attributes {
		if string(kv.Key) == OriginAttribute {
			if kv.Value.AsString() != javaOrigin {
				t.Fatalf("%s = %q", OriginAttribute, kv.Value.AsString())
			}
			return
		}
	}
	t.Fatalf("no %s attribute: %+v", OriginAttribute, spans[0].Attributes)
}
