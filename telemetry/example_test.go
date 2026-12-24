package telemetry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	collog "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"
)

// exportOnly passes on records from INFO up with the listed attributes only.
// A listed value of any other type goes as text: the exporter would add the
// attribute exception.message for an error.
type exportOnly struct {
	next slog.Handler
	keys []string
}

func (h exportOnly) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= slog.LevelInfo && h.next.Enabled(ctx, l)
}

func (h exportOnly) Handle(ctx context.Context, r slog.Record) error {
	var attrs []slog.Attr
	r.Attrs(func(a slog.Attr) bool { attrs = append(attrs, a); return true })
	out := slog.NewRecord(r.Time, r.Level, r.Message, 0)
	out.AddAttrs(h.listed(attrs)...)
	return h.next.Handle(ctx, out)
}

func (h exportOnly) WithAttrs(attrs []slog.Attr) slog.Handler {
	return exportOnly{h.next.WithAttrs(h.listed(attrs)), h.keys}
}

// WithGroup leaves the group's name out; its attributes meet the same list.
func (h exportOnly) WithGroup(string) slog.Handler { return h }

func (h exportOnly) listed(attrs []slog.Attr) (out []slog.Attr) {
	for _, a := range attrs {
		v := a.Value.Resolve()
		if !slices.Contains(h.keys, a.Key) || v.Kind() == slog.KindGroup {
			continue
		}
		if v.Kind() == slog.KindAny {
			v = slog.StringValue(fmt.Sprint(v.Any()))
		}
		out = append(out, slog.Attr{Key: a.Key, Value: v})
	}
	return out
}

// The whole log stays on stdout; what is exported passes a list first.
func ExampleLogger_allowList() {
	var stdout bytes.Buffer
	logger := slog.New(slog.NewMultiHandler(
		slog.NewJSONHandler(&stdout, nil),
		exportOnly{next: Logger("daemon").Handler(), keys: []string{"branch", "reason"}},
	))
	logger.Warn("the push failed", "branch", "main", "reason", "git_failed", "err", "text of the remote")
}

func TestOnlyListedAttributesLeave(t *testing.T) {
	c := newCollector(t, http.StatusOK)
	shutdown, err := Setup(context.Background(), Options{Endpoint: c.URL, NoMetrics: true})
	if err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	logger := slog.New(slog.NewMultiHandler(
		slog.NewJSONHandler(&stdout, &slog.HandlerOptions{Level: slog.LevelDebug}),
		exportOnly{next: Logger("daemon").Handler(), keys: []string{"branch", "reason", "count"}},
	))
	secret := errors.New("planted")
	logger.With("path", "planted", "branch", "main").WithGroup("planted").Warn("the push failed",
		"count", 3, "err", secret, "reason", slog.GroupValue(slog.String("branch", "planted")),
		slog.Group("", slog.String("output", "planted")))
	logger.Warn("a listed error", "reason", errors.New("git_failed"))
	logger.Debug("planted")
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, e := range c.exports() {
		if bytes.Contains(e.body, []byte("planted")) {
			t.Error("something that is not listed left the process")
		}
		var m collog.ExportLogsServiceRequest
		if err := proto.Unmarshal(e.body, &m); err != nil {
			t.Fatal(err)
		}
		for _, r := range m.ResourceLogs[0].ScopeLogs[0].LogRecords {
			line := r.Body.GetStringValue()
			for _, a := range r.Attributes {
				line += " " + a.Key
			}
			got = append(got, line)
		}
	}
	if want := []string{"the push failed branch count", "a listed error reason"}; !slices.Equal(got, want) {
		t.Errorf("exported %q, want %q", got, want)
	}
	if n := strings.Count(stdout.String(), "planted"); n != 6 {
		t.Errorf("stdout is not complete: %d of 6 planted texts\n%s", n, stdout.String())
	}
}
