package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"
)

// checkedAs applies the chain rule as auth.Validator.Middleware does once it
// has checked the bearer: through the seam Middleware left on the context.
func checkedAs(plain bool, subject string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			if decide, ok := ctx.Value(chainSeam).(chainDecider); ok {
				ctx = decide(ctx, plain, subject)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// serviceClient is a plain service client's bearer, checked.
var serviceClient = checkedAs(true, "qits-ci")

func anonymous(next http.Handler) http.Handler { return next }

const stated = "11111111111111111111111111111111"

func chainHeaders() http.Header {
	return http.Header{"Traceparent": {traceparent}, HeaderOrigin: {stated}, HeaderOnBehalfOf: {"alice"}}
}

// TestOnlyAPlainServiceClientStatesTheChain is qits-3430, ChainRuleTest's
// table: a person, agent, exchanged or dyn- caller (all "not plain" here, as
// Claims.PlainServiceClient decides) and an anonymous request start their own
// chain at the request's trace id; the checked caller acts for its own sub.
func TestOnlyAPlainServiceClientStatesTheChain(t *testing.T) {
	cases := []struct {
		name               string
		caller             func(http.Handler) http.Handler
		origin, onBehalfOf string
	}{
		{"plain service client", serviceClient, stated, "alice"},
		{"person, agent, exchanged or dyn- client", checkedAs(false, "bob"), traceID, "bob"},
		{"checked caller with an unusable sub", checkedAs(false, " bob"), traceID, ""},
		{"anonymous", anonymous, traceID, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seen, down := hopAs(t, tc.caller, chainHeaders())
			if seen.OriginTraceID != tc.origin || seen.OnBehalfOf != tc.onBehalfOf {
				t.Fatalf("chain = (%q, %q), want (%q, %q)", seen.OriginTraceID, seen.OnBehalfOf, tc.origin, tc.onBehalfOf)
			}
			if down.Get(HeaderOrigin) != tc.origin || down.Get(HeaderOnBehalfOf) != tc.onBehalfOf {
				t.Fatalf("downstream chain = (%q, %q), want (%q, %q)", down.Get(HeaderOrigin), down.Get(HeaderOnBehalfOf), tc.origin, tc.onBehalfOf)
			}
		})
	}
}

func TestAPlainServiceClientWithoutHeadersStartsItsOwnChainForNobody(t *testing.T) {
	seen, _ := hop(t, http.Header{"Traceparent": {traceparent}})
	if seen.OriginTraceID != traceID || seen.OnBehalfOf != "" {
		t.Fatalf("chain = (%q, %q)", seen.OriginTraceID, seen.OnBehalfOf)
	}
	seen, _ = hop(t, http.Header{"Traceparent": {traceparent}, HeaderOnBehalfOf: {"alice"}})
	if seen.OriginTraceID != traceID || seen.OnBehalfOf != "alice" {
		t.Fatalf("on-behalf-of only: chain = (%q, %q)", seen.OriginTraceID, seen.OnBehalfOf)
	}
}

func TestParseOnBehalfOf(t *testing.T) {
	long := strings.Repeat("é", maxOnBehalfOf)
	for in, want := range map[string]string{
		"alice":           "alice",
		"":                "",
		"   ":             "",
		" alice":          "",
		"alice\t":         "",
		"al\x00ice":       "",
		"al\u0085ice":     "",
		long:              long,
		long + "x":        "",
		"user@example.io": "user@example.io",
	} {
		if got := parseOnBehalfOf(in); got != want {
			t.Errorf("parseOnBehalfOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestTheSpanRecordsTheSettledOrigin: the qits.origin_trace_id attribute ends
// as the chain the caller was given, not the header it sent.
func TestTheSpanRecordsTheSettledOrigin(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp)))
	t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })

	for _, caller := range []func(http.Handler) http.Handler{anonymous, checkedAs(false, "bob")} {
		exp.Reset()
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header = chainHeaders()
		Middleware(caller(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))).ServeHTTP(httptest.NewRecorder(), r)
		spans := exp.GetSpans()
		if len(spans) != 1 {
			t.Fatalf("spans: %d", len(spans))
		}
		var got string
		for _, kv := range spans[0].Attributes {
			if string(kv.Key) == OriginAttribute {
				got = kv.Value.AsString()
			}
		}
		if got != traceID {
			t.Fatalf("%s = %q, want the request's own %q", OriginAttribute, got, traceID)
		}
	}
}
