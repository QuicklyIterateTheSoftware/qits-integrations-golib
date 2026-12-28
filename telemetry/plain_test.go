package telemetry

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	collog "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	otlpcommon "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

// memoryLogExporter records cloned sdklog records for inspection.
type memoryLogExporter struct {
	mu      sync.Mutex
	records []sdklog.Record
}

func (e *memoryLogExporter) Export(_ context.Context, rs []sdklog.Record) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range rs {
		e.records = append(e.records, r.Clone())
	}
	return nil
}

func (e *memoryLogExporter) Shutdown(context.Context) error   { return nil }
func (e *memoryLogExporter) ForceFlush(context.Context) error { return nil }

func (e *memoryLogExporter) attrs(t *testing.T, idx int) map[string]attribute.Value {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if idx >= len(e.records) {
		t.Fatalf("only %d records exported, want index %d", len(e.records), idx)
	}
	got := map[string]attribute.Value{}
	e.records[idx].WalkAttributes(func(kv attribute.KeyValue) bool {
		got[string(kv.Key)] = kv.Value
		return true
	})
	return got
}

func newSDKPlainLogger() (*slog.Logger, *memoryLogExporter) {
	exp := &memoryLogExporter{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(sdklog.NewSimpleProcessor(exp)))
	h := plainHandler{next: otelslog.NewHandler("test", otelslog.WithLoggerProvider(lp))}
	return slog.New(h), exp
}

// testUUID matches the [16]byte + String() shape of ids.UUID and google/uuid.UUID.
type testUUID [16]byte

func (u testUUID) String() string {
	var b [36]byte
	hex.Encode(b[0:8], u[0:4])
	b[8] = '-'
	hex.Encode(b[9:13], u[4:6])
	b[13] = '-'
	hex.Encode(b[14:18], u[6:8])
	b[18] = '-'
	hex.Encode(b[19:23], u[8:10])
	b[23] = '-'
	hex.Encode(b[24:], u[10:])
	return string(b[:])
}

type (
	acmeMode     string
	namedBool    bool
	namedInt     int
	namedInt8    int8
	namedInt16   int16
	namedInt32   int32
	namedInt64   int64
	namedUint    uint
	namedUint8   uint8
	namedUint16  uint16
	namedUint32  uint32
	namedUint64  uint64
	namedUintptr uintptr
	namedFloat32 float32
	namedFloat64 float64
)

type ptrStringer struct{ text string }

func (p *ptrStringer) String() string { return p.text }

type plainStruct struct{ A int }

type namedError string

func (e namedError) Error() string { return "err:" + string(e) }

type stringerError struct{ msg string }

func (e stringerError) Error() string  { return "error:" + e.msg }
func (e stringerError) String() string { return "string:" + e.msg }

type textMarshalerOnly struct {
	called *int
	text   string
}

func (m textMarshalerOnly) MarshalText() ([]byte, error) {
	if m.called != nil {
		*m.called++
	}
	return []byte(m.text), nil
}

type countingLogValuer struct {
	calls *int
	val   slog.Value
}

func (c countingLogValuer) LogValue() slog.Value {
	*c.calls++
	return c.val
}

type cyclicPtr *cyclicPtr

func TestPlainHandlerNamedPrimitives(t *testing.T) {
	log, exp := newSDKPlainLogger()

	mode := acmeMode("production")
	modePtr := &mode
	modePtrPtr := &modePtr
	var nilModePtr *acmeMode

	log.Info("primitives",
		"str", acmeMode("production"),
		"bool", namedBool(true),
		"int", namedInt(-42),
		"int8", namedInt8(-8),
		"int16", namedInt16(-16),
		"int32", namedInt32(-32),
		"int64", namedInt64(-64),
		"uint", namedUint(42),
		"uint8", namedUint8(8),
		"uint16", namedUint16(16),
		"uint32", namedUint32(32),
		"uint64", namedUint64(64),
		"uint64_big", namedUint64(math.MaxUint64),
		"uintptr", namedUintptr(0x1000),
		"float32", namedFloat32(1.5),
		"float64", namedFloat64(3.25),
		"ptr", modePtr,
		"ptr_ptr", modePtrPtr,
		"nil_ptr", nilModePtr,
	)

	got := exp.attrs(t, 0)
	for k, v := range got {
		if v.Type() == attribute.STRING && strings.HasPrefix(v.AsString(), "unhandled:") {
			t.Errorf("%s exported as unhandled: %q", k, v.AsString())
		}
	}

	assertAttr := func(key string, wantType attribute.Type, wantEmit string) {
		t.Helper()
		v, ok := got[key]
		if !ok {
			t.Errorf("missing attribute %q", key)
			return
		}
		if v.Type() != wantType {
			t.Errorf("%s: type = %s, want %s (emit=%s)", key, v.Type(), wantType, v.Emit())
		}
		if v.Emit() != wantEmit {
			t.Errorf("%s: emit = %q, want %q", key, v.Emit(), wantEmit)
		}
	}

	assertAttr("str", attribute.STRING, "production")
	assertAttr("bool", attribute.BOOL, "true")
	assertAttr("int", attribute.INT64, "-42")
	assertAttr("int8", attribute.INT64, "-8")
	assertAttr("int16", attribute.INT64, "-16")
	assertAttr("int32", attribute.INT64, "-32")
	assertAttr("int64", attribute.INT64, "-64")
	assertAttr("uint", attribute.INT64, "42")
	assertAttr("uint8", attribute.INT64, "8")
	assertAttr("uint16", attribute.INT64, "16")
	assertAttr("uint32", attribute.INT64, "32")
	assertAttr("uint64", attribute.INT64, "64")
	assertAttr("uint64_big", attribute.FLOAT64, fmt.Sprint(float64(uint64(math.MaxUint64))))
	assertAttr("uintptr", attribute.INT64, "4096")
	assertAttr("float32", attribute.FLOAT64, "1.5")
	assertAttr("float64", attribute.FLOAT64, "3.25")
	assertAttr("ptr", attribute.STRING, "production")
	assertAttr("ptr_ptr", attribute.STRING, "production")
	if v, ok := got["nil_ptr"]; !ok || v.Type() != attribute.INVALID {
		t.Errorf("nil_ptr = (%v, %s), want empty attribute.Value", ok, v.Type())
	}
}

func TestPlainHandlerStringersAndSlices(t *testing.T) {
	log, exp := newSDKPlainLogger()

	u1 := testUUID{0x01, 0xa2, 0x52, 0x25, 0x9c, 0xdf, 0x70, 0xff, 0xac, 0x88, 0x5d, 0xf3, 0x00, 0xbb, 0x64, 0xa6}
	u2 := testUUID{0x01, 0x93, 0xa1, 0xb2, 0xc3, 0xd4, 0x7e, 0x5f, 0x8a, 0x9b, 0x0c, 0x1d, 0x2e, 0x3f, 0x4a, 0x5b}
	ip := netip.MustParseAddr("10.20.30.40")
	ps := &ptrStringer{text: "hello"}
	var nilUUID *testUUID
	var nilPS *ptrStringer

	log.Info("stringers",
		"uuid", u1,
		"uuid_ptr", &u1,
		"uuid_nil", nilUUID,
		"ptr_str", ps,
		"ptr_str_nil", nilPS,
		"ip", ip,
		"uuids", []testUUID{u1, u2},
		"uuid_arr", [2]testUUID{u1, u2},
		"uuid_ptrs", []*testUUID{&u1, nil},
		"mixed_stringers", []fmt.Stringer{u1, nil, nilUUID, nilPS, ps},
		"empty_uuids", []testUUID(nil),
		"modes", []acmeMode{"staging", "production"},
		"mode_arr", [2]acmeMode{"a", "b"},
		"bools", []namedBool{true, false},
		"ints", []namedInt{-1, 2},
		"uints", []namedUint16{80, 443},
		"uintptrs", []namedUintptr{0x10, 0x20},
		"floats", []namedFloat32{1.5, 2.5},
	)

	got := exp.attrs(t, 0)

	want := map[string]struct {
		typ  attribute.Type
		emit string
	}{
		"uuid":            {attribute.STRING, "01a25225-9cdf-70ff-ac88-5df300bb64a6"},
		"uuid_ptr":        {attribute.STRING, "01a25225-9cdf-70ff-ac88-5df300bb64a6"},
		"ptr_str":         {attribute.STRING, "hello"},
		"ip":              {attribute.STRING, "10.20.30.40"},
		"uuids":           {attribute.SLICE, `["01a25225-9cdf-70ff-ac88-5df300bb64a6","0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"]`},
		"uuid_arr":        {attribute.SLICE, `["01a25225-9cdf-70ff-ac88-5df300bb64a6","0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"]`},
		"uuid_ptrs":       {attribute.SLICE, `["01a25225-9cdf-70ff-ac88-5df300bb64a6",""]`},
		"mixed_stringers": {attribute.SLICE, `["01a25225-9cdf-70ff-ac88-5df300bb64a6","","","","hello"]`},
		"empty_uuids":     {attribute.SLICE, `[]`},
		"modes":           {attribute.SLICE, `["staging","production"]`},
		"mode_arr":        {attribute.SLICE, `["a","b"]`},
		"bools":           {attribute.SLICE, `[true,false]`},
		"ints":            {attribute.SLICE, `[-1,2]`},
		"uints":           {attribute.SLICE, `[80,443]`},
		"uintptrs":        {attribute.SLICE, `[16,32]`},
		"floats":          {attribute.SLICE, `[1.5,2.5]`},
	}

	for k, w := range want {
		v, ok := got[k]
		if !ok {
			t.Errorf("missing %q", k)
			continue
		}
		if v.Type() != w.typ {
			t.Errorf("%s: type = %s, want %s (emit=%s)", k, v.Type(), w.typ, v.Emit())
		}
		if v.Emit() != w.emit {
			t.Errorf("%s: emit = %s, want %s", k, v.Emit(), w.emit)
		}
	}
	for _, nilKey := range []string{"uuid_nil", "ptr_str_nil"} {
		if v, ok := got[nilKey]; !ok || v.Type() != attribute.INVALID {
			t.Errorf("%s = (%v, %s), want empty attribute.Value", nilKey, ok, v.Type())
		}
	}
}

func TestPlainHandlerUntouchedSpecialTypesAndErrors(t *testing.T) {
	log, exp := newSDKPlainLogger()

	tmCalls := 0
	tm := textMarshalerOnly{called: &tmCalls, text: "secret"}
	now := time.Unix(1700000000, 123456789).UTC()
	dur := 250 * time.Millisecond
	raw := []byte{0xde, 0xad, 0xbe, 0xef}
	av := attribute.IntValue(99)
	plainStr := "untouched-ptr"
	st := &plainStruct{A: 7}

	// Self-referential pointer type must not loop in needsPlain / plainValue.
	var cyc cyclicPtr
	cyc = &cyc
	if needsPlain(slog.Any("cyc", cyc)) {
		t.Error("needsPlain(cyclicPtr) = true, want false")
	}
	if _, changed := plainValue(cyc); changed {
		t.Error("plainValue(cyclicPtr) changed = true, want false")
	}

	log.Info("special",
		"err", errors.New("top-level-boom"),
		"bytes", raw,
		"otel_val", av,
		"otel_ptr", &av,
		"otel_slice", []attribute.Value{attribute.IntValue(1), attribute.BoolValue(true)},
		"when", now,
		"took", dur,
		"text_marshaler", tm,
		"plain_str_ptr", &plainStr,
		"struct_ptr", st,
		"struct_nil", (*plainStruct)(nil),
		"named_errs", []namedError{"one", "two"},
		slog.Group("nested",
			"err", stringerError{msg: "inside"},
			"mode", acmeMode("dev"),
		),
	)

	if tmCalls != 0 {
		t.Fatalf("encoding.TextMarshaler.MarshalText called %d times, want 0", tmCalls)
	}

	got := exp.attrs(t, 0)

	// Top-level error promoted to exception.message by otelslog.
	if v, ok := got["exception.message"]; !ok || v.Type() != attribute.STRING || v.AsString() != "top-level-boom" {
		t.Errorf("exception.message = (%v, %s, %q), want \"top-level-boom\"", ok, v.Type(), v.Emit())
	}
	if _, ok := got["err"]; ok {
		t.Errorf("top-level err should be promoted to exception.message, not kept as err")
	}

	// []byte keeps BYTESLICE.
	if v := got["bytes"]; v.Type() != attribute.BYTESLICE || !bytes.Equal(v.AsByteSlice(), raw) {
		t.Errorf("bytes = (%s, %x), want BYTESLICE %x", v.Type(), v.AsByteSlice(), raw)
	}

	// attribute.Value keeps its typed OTel value instead of String().
	if v := got["otel_val"]; v.Type() != attribute.INT64 || v.AsInt64() != 99 {
		t.Errorf("otel_val = (%s, %s), want INT64 99", v.Type(), v.Emit())
	}
	if v := got["otel_ptr"]; v.Type() != attribute.INT64 || v.AsInt64() != 99 {
		t.Errorf("otel_ptr = (%s, %s), want INT64 99", v.Type(), v.Emit())
	}
	if v := got["otel_slice"]; v.Type() != attribute.SLICE || v.Emit() != "[1,true]" {
		t.Errorf("otel_slice = (%s, %s), want SLICE [1,true]", v.Type(), v.Emit())
	}

	// time.Time and time.Duration preserve native otelslog int64 nanosecond encoding.
	if v := got["when"]; v.Type() != attribute.INT64 || v.AsInt64() != now.UnixNano() {
		t.Errorf("when = (%s, %s), want INT64 %d", v.Type(), v.Emit(), now.UnixNano())
	}
	if v := got["took"]; v.Type() != attribute.INT64 || v.AsInt64() != dur.Nanoseconds() {
		t.Errorf("took = (%s, %s), want INT64 %d", v.Type(), v.Emit(), dur.Nanoseconds())
	}

	if v := got["plain_str_ptr"]; v.Type() != attribute.STRING || v.AsString() != "untouched-ptr" {
		t.Errorf("plain_str_ptr = (%s, %q), want \"untouched-ptr\"", v.Type(), v.Emit())
	}
	if v := got["struct_ptr"]; v.Type() != attribute.STRING || v.AsString() != "{A:7}" {
		t.Errorf("struct_ptr = (%s, %q), want \"{A:7}\"", v.Type(), v.Emit())
	}
	if v := got["struct_nil"]; v.Type() != attribute.INVALID {
		t.Errorf("struct_nil = %s, want empty", v.Type())
	}
	if v := got["named_errs"]; v.Type() != attribute.SLICE || v.Emit() != `["err:one","err:two"]` {
		t.Errorf("named_errs = (%s, %s), want [\"err:one\",\"err:two\"]", v.Type(), v.Emit())
	}

	// In-group error keeps Error() (not String()).
	if v := got["nested"]; v.Type() != attribute.MAP || v.Emit() != `{"err":"error:inside","mode":"dev"}` {
		t.Errorf("nested = (%s, %s), want {\"err\":\"error:inside\",\"mode\":\"dev\"}", v.Type(), v.Emit())
	}

	// Top-level named error also promotes to exception.message.
	log.Error("named error", "err", stringerError{msg: "top"})
	got2 := exp.attrs(t, 1)
	if v := got2["exception.message"]; v.AsString() != "error:top" {
		t.Errorf("named error exception.message = %q, want \"error:top\"", v.AsString())
	}
}

func TestPlainHandlerGroupsLogValuerWithAttrsAndWithGroup(t *testing.T) {
	log, exp := newSDKPlainLogger()
	u := testUUID{0x01, 0xa2, 0x52, 0x25, 0x9c, 0xdf, 0x70, 0xff, 0xac, 0x88, 0x5d, 0xf3, 0x00, 0xbb, 0x64, 0xa6}

	// LogValuer resolved exactly once in each case.
	var cNamed, cGroup, cPlain, cErr int
	log.Info("valuers",
		"named", countingLogValuer{calls: &cNamed, val: slog.AnyValue(acmeMode("prod"))},
		"grp", countingLogValuer{calls: &cGroup, val: slog.GroupValue(slog.Any("m", acmeMode("stage")))},
		"plain", countingLogValuer{calls: &cPlain, val: slog.StringValue("ok")},
		"err", countingLogValuer{calls: &cErr, val: slog.AnyValue(errors.New("lazy-boom"))},
		slog.Group("", slog.Any("inlined", acmeMode("flat"))),
		slog.Group("outer",
			slog.Group("", slog.Any("inner_flat", acmeMode("deep"))),
			slog.Group("untouched", slog.String("k", "v")),
		),
	)

	if cNamed != 1 || cGroup != 1 || cPlain != 1 || cErr != 1 {
		t.Fatalf("LogValue call counts = (%d, %d, %d, %d), want all 1", cNamed, cGroup, cPlain, cErr)
	}
	got := exp.attrs(t, 0)
	if got["named"].AsString() != "prod" {
		t.Errorf("named = %q, want prod", got["named"].Emit())
	}
	if got["grp"].Emit() != `{"m":"stage"}` {
		t.Errorf("grp = %s, want {\"m\":\"stage\"}", got["grp"].Emit())
	}
	if got["plain"].AsString() != "ok" {
		t.Errorf("plain = %q, want ok", got["plain"].Emit())
	}
	if got["exception.message"].AsString() != "lazy-boom" {
		t.Errorf("exception.message = %q, want lazy-boom", got["exception.message"].Emit())
	}
	if got["inlined"].AsString() != "flat" {
		t.Errorf("inlined = %q, want flat", got["inlined"].Emit())
	}
	if got["outer"].Emit() != `{"inner_flat":"deep","untouched":{"k":"v"}}` {
		t.Errorf("outer = %s", got["outer"].Emit())
	}

	// WithGroup("") returns the exact same handler per slog.Handler contract.
	h := log.Handler()
	if h.WithGroup("") != h {
		t.Fatal("WithGroup(\"\") did not return handler unchanged")
	}

	// WithAttrs + WithGroup pre-converts bound attributes and handles <= 5 inline record path.
	bound := log.With("bound_plain", "yes", "bound_mode", acmeMode("bound"), "bound_id", &u).
		WithGroup("req").
		With("req_mode", acmeMode("fast"))
	bound.Info("small", "id", u, "count", namedInt(3))

	gotBound := exp.attrs(t, 1)
	if gotBound["bound_plain"].AsString() != "yes" {
		t.Errorf("bound_plain = %q", gotBound["bound_plain"].Emit())
	}
	if gotBound["bound_mode"].AsString() != "bound" {
		t.Errorf("bound_mode = %q", gotBound["bound_mode"].Emit())
	}
	if gotBound["bound_id"].AsString() != u.String() {
		t.Errorf("bound_id = %q", gotBound["bound_id"].Emit())
	}
	wantReq := fmt.Sprintf(`{"count":3,"id":%q,"req_mode":"fast"}`, u.String())
	if gotBound["req"].Emit() != wantReq {
		t.Errorf("req = %s, want %s", gotBound["req"].Emit(), wantReq)
	}
}

func TestLoggerExportsPlainValuesOverOTLP(t *testing.T) {
	c := newCollector(t, http.StatusOK)
	shutdown, err := Setup(context.Background(), Options{Endpoint: c.URL, NoMetrics: true})
	if err != nil {
		t.Fatal(err)
	}

	u := testUUID{0x01, 0xa2, 0x52, 0x25, 0x9c, 0xdf, 0x70, 0xff, 0xac, 0x88, 0x5d, 0xf3, 0x00, 0xbb, 0x64, 0xa6}
	Logger("qits-test").Info("listening",
		"acmeMode", acmeMode("production"),
		"port", namedInt(8443),
		"enabled", namedBool(true),
		"id", u,
		"err", errors.New("minor"),
	)

	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	attrs := map[string]*otlpcommon.AnyValue{}
	for _, e := range c.exports() {
		if e.path != "/v1/logs" {
			continue
		}
		var req collog.ExportLogsServiceRequest
		if err := proto.Unmarshal(e.body, &req); err != nil {
			t.Fatal(err)
		}
		for _, rl := range req.ResourceLogs {
			for _, sl := range rl.ScopeLogs {
				for _, lr := range sl.LogRecords {
					for _, kv := range lr.Attributes {
						attrs[kv.Key] = kv.Value
					}
				}
			}
		}
	}

	if got := attrs["acmeMode"].GetStringValue(); got != "production" {
		t.Errorf("acmeMode = %q, want \"production\"", got)
	}
	if got := attrs["port"].GetIntValue(); got != 8443 {
		t.Errorf("port = %d, want 8443", got)
	}
	if got := attrs["enabled"].GetBoolValue(); !got {
		t.Errorf("enabled = %v, want true", got)
	}
	if got := attrs["id"].GetStringValue(); got != u.String() {
		t.Errorf("id = %q, want %q", got, u.String())
	}
	if got := attrs["exception.message"].GetStringValue(); got != "minor" {
		t.Errorf("exception.message = %q, want \"minor\"", got)
	}
}

type noopHandler struct{}

func (noopHandler) Enabled(context.Context, slog.Level) bool  { return true }
func (noopHandler) Handle(context.Context, slog.Record) error { return nil }
func (h noopHandler) WithAttrs([]slog.Attr) slog.Handler      { return h }
func (h noopHandler) WithGroup(string) slog.Handler           { return h }

func plainRecord(n int) slog.Record {
	r := slog.NewRecord(time.Unix(1700000000, 0), slog.LevelInfo, "plain record", 0)
	base := []slog.Attr{
		slog.String("service", "qits-demo"),
		slog.Int("status", 200),
		slog.Bool("ok", true),
		slog.Any("err", errors.New("boom")),
		slog.Any("raw", []byte("abc")),
		slog.Int64("i64", 123),
		slog.Uint64("u64", 456),
		slog.Float64("f64", 1.25),
		slog.Time("ts", time.Unix(1700000000, 0)),
		slog.Duration("dur", time.Second),
		slog.Any("otel", attribute.IntValue(7)),
		slog.Any("strs", []string{"a", "b"}),
		slog.Any("ints", []int{1, 2}),
		slog.Any("nil", nil),
		slog.Any("struct_ptr", &plainStruct{A: 1}),
		slog.Group("grp", slog.String("k", "v"), slog.Int("n", 2)),
	}
	if n > len(base) {
		n = len(base)
	}
	r.AddAttrs(base[:n]...)
	return r
}

type spyWithAttrsHandler struct {
	noopHandler
	got []slog.Attr
}

func (s *spyWithAttrsHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	s.got = attrs
	return s
}

func TestPlainHandlerZeroAllocsFastPath(t *testing.T) {
	ctx := context.Background()
	h := plainHandler{next: noopHandler{}}

	empty := slog.NewRecord(time.Unix(1700000000, 0), slog.LevelInfo, "empty", 0)
	if allocs := testing.AllocsPerRun(100, func() {
		_ = h.Handle(ctx, empty)
	}); allocs != 0 {
		t.Errorf("empty record allocs = %.0f, want 0", allocs)
	}

	small := plainRecord(5)
	if allocs := testing.AllocsPerRun(100, func() {
		_ = h.Handle(ctx, small)
	}); allocs != 0 {
		t.Errorf("5 plain attrs allocs = %.0f, want 0", allocs)
	}

	large := plainRecord(16)
	if allocs := testing.AllocsPerRun(100, func() {
		_ = h.Handle(ctx, large)
	}); allocs != 0 {
		t.Errorf("16 plain attrs allocs = %.0f, want 0", allocs)
	}

	// WithAttrs passes the caller's slice straight through without copying when nothing changes.
	bound := []slog.Attr{
		slog.String("a", "b"),
		slog.Int("n", 1),
		slog.Any("err", errors.New("e")),
		slog.Any("raw", []byte("x")),
		slog.Group("g", slog.String("k", "v")),
	}
	spy := &spyWithAttrsHandler{}
	_ = (plainHandler{next: spy}).WithAttrs(bound)
	if len(spy.got) != len(bound) || &spy.got[0] != &bound[0] {
		t.Error("WithAttrs copied plain attrs slice unnecessarily")
	}

	if allocs := testing.AllocsPerRun(100, func() {
		_ = h.WithGroup("")
	}); allocs != 0 {
		t.Errorf("WithGroup(\"\") allocs = %.0f, want 0", allocs)
	}

	// Verify 0 extra allocations compared to bare otelslog on plain records.
	lp := sdklog.NewLoggerProvider()
	bare := otelslog.NewHandler("bench", otelslog.WithLoggerProvider(lp))
	wrapped := plainHandler{next: bare}
	bareAllocs := testing.AllocsPerRun(100, func() {
		_ = bare.Handle(ctx, small)
	})
	wrappedAllocs := testing.AllocsPerRun(100, func() {
		_ = wrapped.Handle(ctx, small)
	})
	if wrappedAllocs != bareAllocs {
		t.Errorf("wrapped otelslog allocs = %.0f, bare = %.0f (want 0 extra)", wrappedAllocs, bareAllocs)
	}
}

func BenchmarkPlainHandlerFastPath(b *testing.B) {
	ctx := context.Background()
	h := plainHandler{next: noopHandler{}}
	r := plainRecord(16)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = h.Handle(ctx, r)
	}
}

func BenchmarkPlainHandlerSlowPathInline(b *testing.B) {
	ctx := context.Background()
	h := plainHandler{next: noopHandler{}}
	r := slog.NewRecord(time.Unix(1700000000, 0), slog.LevelInfo, "slow", 0)
	r.AddAttrs(
		slog.String("service", "qits-demo"),
		slog.Any("mode", acmeMode("production")),
		slog.Int("status", 200),
	)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = h.Handle(ctx, r)
	}
}

func BenchmarkPlainHandlerSlowPathLarge(b *testing.B) {
	ctx := context.Background()
	h := plainHandler{next: noopHandler{}}
	r := plainRecord(6)
	r.AddAttrs(slog.Any("mode", acmeMode("production")))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = h.Handle(ctx, r)
	}
}

func BenchmarkOtelSlogBareFastPath(b *testing.B) {
	ctx := context.Background()
	lp := sdklog.NewLoggerProvider()
	h := otelslog.NewHandler("bench", otelslog.WithLoggerProvider(lp))
	r := plainRecord(5)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = h.Handle(ctx, r)
	}
}

func BenchmarkOtelSlogWrappedFastPath(b *testing.B) {
	ctx := context.Background()
	lp := sdklog.NewLoggerProvider()
	h := plainHandler{next: otelslog.NewHandler("bench", otelslog.WithLoggerProvider(lp))}
	r := plainRecord(5)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_ = h.Handle(ctx, r)
	}
}
