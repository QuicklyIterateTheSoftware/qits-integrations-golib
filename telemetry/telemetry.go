// Package telemetry exports traces, metrics and logs over OTLP/HTTP to
// qits-observability, with the service's own bearer on every export.
//
// The endpoint is QITS_TELEMETRY_ENDPOINT, else
// https://observability.qits.$QITS_DOMAIN/observability/api/otel; each signal
// goes to <endpoint>/v1/traces, /v1/metrics and /v1/logs, as with
// qits-telemetry-core. The resource honours OTEL_SERVICE_NAME and
// OTEL_RESOURCE_ATTRIBUTES.
//
// Setup installs the providers globally, sets the W3C propagator and returns a
// shutdown function that flushes what is buffered. Logs reach the collector
// through the slog handler that Logger returns.
//
// Setup also starts the metrics every service exports, as Quarkus does for
// the Java services: the Go runtime, the process, the container's cgroup v2
// (so child processes count) and the SDK's own otel.sdk.* metrics. metrics.go
// and host_linux.go list the names.
//
// A sender that is not a service, such as a daemon that starts other people's
// programs, sets Options.NoMetrics, ResourceAttributes and OnRefused, and
// bounds the shutdown with its context.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/contrib/instrumentation/runtime"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/log/global"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// TokenSource gives the bearer for each export. auth.ClientCredentials is one.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// Options for Setup. The zero value reads everything from the environment.
type Options struct {
	// Endpoint is the OTLP base; Endpoint() when empty.
	Endpoint string
	// Tokens supplies the bearer. With nil, exports go without one.
	Tokens TokenSource
	// Timeout of one export with its repeated requests; 10 seconds when zero.
	Timeout time.Duration
	// MetricInterval between metric exports; 60 seconds when zero.
	MetricInterval time.Duration
	// Client does the export requests; a plain http.Client when nil. Its
	// transport gets the bearer added.
	Client *http.Client
	// AllowedHosts are further origins that may get the bearer, as in
	// BearerAllowed. By default only https hosts under qits.$QITS_DOMAIN and
	// https://nodes.$QITS_DOMAIN get it, so an endpoint elsewhere receives exports without the bearer.
	AllowedHosts []string
	// ResourceAttributes join those of OTEL_SERVICE_NAME and
	// OTEL_RESOURCE_ATTRIBUTES and win over them.
	ResourceAttributes map[string]string
	// NoMetrics exports no metrics. Setup then leaves the process environment
	// alone, which it otherwise writes to turn on the SDK's own metrics.
	NoMetrics bool
	// OnRefused, when set, makes a 401 or 403 pause every export for
	// RefusalPause. What would be sent meanwhile is dropped. It is called with
	// the status, and again only for a refusal after an accepted export. It
	// runs inside an export: it may log, but must not wait for the shutdown.
	OnRefused func(status int)
}

// ErrNoEndpoint means neither QITS_TELEMETRY_ENDPOINT nor QITS_DOMAIN is set.
var ErrNoEndpoint = errors.New("telemetry: no endpoint (QITS_TELEMETRY_ENDPOINT or QITS_DOMAIN)")

// Endpoint returns the OTLP base address from the environment, or "".
func Endpoint() string {
	if e := strings.TrimSpace(os.Getenv("QITS_TELEMETRY_ENDPOINT")); e != "" {
		return strings.TrimRight(e, "/")
	}
	if d := strings.TrimSpace(os.Getenv("QITS_DOMAIN")); d != "" {
		return "https://observability.qits." + d + "/observability/api/otel"
	}
	return ""
}

// Setup starts the exporters and installs them as the global providers. Call
// the returned function on shutdown. With no endpoint it returns
// ErrNoEndpoint and a no-op shutdown, and the service runs without export.
func Setup(ctx context.Context, opts Options) (shutdown func(context.Context) error, err error) {
	noop := func(context.Context) error { return nil }
	endpoint := opts.Endpoint
	if endpoint == "" {
		endpoint = Endpoint()
	}
	if endpoint == "" {
		return noop, ErrNoEndpoint
	}
	endpoint = strings.TrimRight(endpoint, "/")
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	interval := opts.MetricInterval
	if interval == 0 {
		interval = 60 * time.Second
	}

	client := &http.Client{}
	if opts.Client != nil {
		c := *opts.Client
		client = &c
	}
	if opts.Tokens != nil {
		client.Transport = &bearerTransport{base: client.Transport, tokens: opts.Tokens, allowed: opts.AllowedHosts}
		if client.CheckRedirect == nil {
			client.CheckRedirect = keepBearerOnRedirect("", opts.AllowedHosts)
		}
	}
	if opts.OnRefused != nil {
		client.Transport = &refusalTransport{base: client.Transport, onRefused: opts.OnRefused}
	}

	var attrs []attribute.KeyValue
	for k, v := range opts.ResourceAttributes {
		attrs = append(attrs, attribute.String(k, v))
	}

	res, err := resource.New(ctx,
		resource.WithFromEnv(), // OTEL_SERVICE_NAME, OTEL_RESOURCE_ATTRIBUTES
		resource.WithAttributes(attrs...),
		resource.WithTelemetrySDK(),
	)
	if err != nil && res == nil {
		return noop, fmt.Errorf("telemetry: resource: %w", err)
	}

	if !opts.NoMetrics {
		enableSDKObservability()
	}

	traceExp, err := otlptracehttp.New(ctx,
		otlptracehttp.WithEndpointURL(endpoint+"/v1/traces"),
		otlptracehttp.WithHTTPClient(client))
	if err != nil {
		return noop, fmt.Errorf("telemetry: trace exporter: %w", err)
	}
	logExp, err := otlploghttp.New(ctx,
		otlploghttp.WithEndpointURL(endpoint+"/v1/logs"),
		otlploghttp.WithHTTPClient(client))
	if err != nil {
		return noop, fmt.Errorf("telemetry: log exporter: %w", err)
	}

	stopMetrics := noop
	if !opts.NoMetrics {
		metricExp, err := otlpmetrichttp.New(ctx,
			otlpmetrichttp.WithEndpointURL(endpoint+"/v1/metrics"),
			otlpmetrichttp.WithHTTPClient(client))
		if err != nil {
			return noop, fmt.Errorf("telemetry: metric exporter: %w", err)
		}
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithResource(res),
			sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metricExp, sdkmetric.WithInterval(interval), sdkmetric.WithTimeout(timeout),
				sdkmetric.WithProducer(runtime.NewProducer()))))
		if err := startServiceMetrics(mp); err != nil {
			return noop, errors.Join(err, mp.Shutdown(ctx))
		}
		// The meter provider is global before the trace and log providers are
		// built, so their own otel.sdk.* instruments land on it.
		otel.SetMeterProvider(mp)
		stopMetrics = mp.Shutdown
	}
	// The limit is the processors', here and above: an exporter ignores its own
	// WithTimeout once it is given a client, and tries a failed request again.
	tp := sdktrace.NewTracerProvider(sdktrace.WithResource(res),
		sdktrace.WithBatcher(traceExp, sdktrace.WithExportTimeout(timeout)))
	lp := sdklog.NewLoggerProvider(sdklog.WithResource(res),
		sdklog.WithProcessor(sdklog.NewBatchProcessor(logExp, sdklog.WithExportTimeout(timeout))))

	otel.SetTracerProvider(tp)
	global.SetLoggerProvider(lp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))

	return func(ctx context.Context) error {
		return errors.Join(tp.Shutdown(ctx), stopMetrics(ctx), lp.Shutdown(ctx))
	}, nil
}

// Logger returns a slog.Logger whose records are exported as OTLP logs
// through the global logger provider, with the trace and span of the context
// passed to its *Context methods. Named primitive types are exported as their
// plain values and fmt.Stringer values (such as UUIDs) as strings.
func Logger(name string) *slog.Logger {
	return slog.New(plainHandler{next: otelslog.NewHandler(name)})
}

// bearerTransport adds the bearer at send time, so a renewed token is used
// on the next export without rebuilding the exporter. It adds it only where
// BearerAllowed admits the destination, and never after a redirect.
type bearerTransport struct {
	base    http.RoundTripper
	tokens  TokenSource
	allowed []string
}

func (b *bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	if r.Response != nil || !BearerAllowed(r.URL, "", b.allowed) {
		return base.RoundTrip(r)
	}
	tok, err := b.tokens.Token(r.Context())
	if err != nil {
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, fmt.Errorf("telemetry: no bearer for the export: %w", err)
	}
	req := r.Clone(r.Context())
	req.Header.Set("Authorization", "Bearer "+tok)
	return base.RoundTrip(req)
}
