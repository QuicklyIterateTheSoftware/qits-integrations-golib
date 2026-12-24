package apicall

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// call hands the request target to read, as a generated handler would.
func call(t *testing.T, target string, read func(Call), options ...Options) {
	t.Helper()
	Handler(nil, func(_ context.Context, c Call) (Answer, error) {
		read(c)
		return Empty(http.StatusNoContent), nil
	}, options...).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, target, nil))
}

// "?dryRun=" and "?dryRun" are given and empty. Read as absent, they once
// would have started a run that writes.
func TestAnEmptyParameterIsNotAnAbsentOne(t *testing.T) {
	const absent, empty, wrong = "absent", "empty", "wrong"
	for _, c := range []struct{ target, strict, loose string }{
		{"/?dryRun=", empty, absent},
		{"/?dryRun", empty, absent},
		{"/", absent, absent},
		{"/?dryrun=true", absent, absent},
		{"/?dryRun=%20", wrong, absent},
		{"/?dryRun=true", "true", "true"},
		{"/?dryRun=%20true%20", wrong, "true"},
		{"/?dryRun=perhaps", wrong, wrong},
	} {
		for _, o := range []struct {
			options []Options
			want    string
		}{{nil, c.strict}, {[]Options{{LooseParameters: true}}, c.loose}} {
			call(t, c.target, func(call Call) {
				v, err := Optional(call, "query", "dryRun", Bool)
				var refused *ParameterError
				got := absent
				switch {
				case errors.Is(err, ErrEmpty):
					got = empty
				case errors.As(err, &refused) && refused.Name == "dryRun" && refused.In == "query":
					got = wrong
				case err != nil:
					t.Errorf("%s: %v", c.target, err)
				case v != nil && *v:
					got = "true"
				}
				if got != o.want {
					t.Errorf("%s with %+v is %s, want %s", c.target, o.options, got, o.want)
				}
			}, o.options...)
		}
	}
}

func TestABooleanIsTrueOrFalseAndNothingElse(t *testing.T) {
	for _, c := range []struct {
		value         string
		strict, short string
	}{
		{"true", "true", "true"}, {"TRUE", "true", "true"}, {"tRuE", "true", "true"},
		{"false", "false", "false"}, {"False", "false", "false"}, {"FALSE", "false", "false"},
		{"1", "error", "true"}, {"t", "error", "true"}, {"T", "error", "true"},
		{"0", "error", "false"}, {"f", "error", "false"}, {"F", "error", "false"},
		{"yes", "error", "error"}, {"no", "error", "error"}, {"on", "error", "error"}, {"2", "error", "error"},
		{"truex", "error", "error"}, {"%20true", "error", "error"}, {"true%20", "error", "error"}, {"null", "error", "error"},
	} {
		for _, o := range []struct {
			options Options
			want    string
		}{{Options{}, c.strict}, {Options{ShortBooleans: true}, c.short}} {
			call(t, "/?force="+c.value+"&all=true&all="+c.value, func(call Call) {
				said := func(v bool, err error) string {
					var wrong *ParameterError
					if errors.As(err, &wrong) && call.Text("query", "force") == wrong.Value {
						return "error"
					}
					return strconv.FormatBool(v)
				}
				v, err := Optional(call, "query", "force", Bool)
				if got := said(v != nil && *v, err); got != o.want {
					t.Errorf("force=%s with %+v is %s, want %s", c.value, o.options, got, o.want)
				}
				all, err := List(call, "all", Bool)
				if got := said(len(all) == 2 && all[1], err); got != o.want {
					t.Errorf("the second all=%s with %+v is %s, want %s", c.value, o.options, got, o.want)
				}
				if v != nil && err != nil {
					t.Errorf("force=%s is an error with a value", c.value)
				}
			}, o.options)
		}
	}
	// The option is for booleans alone.
	call(t, "/?n=t&s=1", func(call Call) {
		if _, err := Optional(call, "query", "n", Int32); err == nil {
			t.Error("t is a number")
		}
		if s := call.Text("query", "s"); s != "1" {
			t.Errorf("the text 1 is %q", s)
		}
	}, Options{ShortBooleans: true})
}

func TestEveryTypedParameterRefusesAnEmptyOne(t *testing.T) {
	state := func(s string) (string, error) { return s, &EnumError{Enum: "State", Value: s} }
	target := "/?a=&l=1&l=&l=2"
	call(t, target, func(c Call) {
		for name, err := range map[string]error{
			"bool":     second(Optional(c, "query", "a", Bool)),
			"int32":    second(Optional(c, "query", "a", Int32)),
			"int64":    second(Optional(c, "query", "a", Int64)),
			"float32":  second(Optional(c, "query", "a", Float32)),
			"float64":  second(Optional(c, "query", "a", Float64)),
			"time":     second(Optional(c, "query", "a", Time)),
			"enum":     second(OrZero(c, "query", "a", state)),
			"required": second(Required(c, "query", "a", Bool)),
			"list":     second(List(c, "l", Int32)),
		} {
			if !errors.Is(err, ErrEmpty) {
				t.Errorf("an empty %s: %v", name, err)
			}
		}
		if _, err := Required(c, "query", "absent", Bool); !errors.Is(err, ErrMissing) {
			t.Errorf("an absent required one: %v", err)
		}
		if !c.Given("query", "a") || c.Given("query", "absent") || c.Text("query", "a") != "" {
			t.Error("an empty string is not told from an absent one")
		}
	})
	call(t, target, func(c Call) {
		if l, err := List(c, "l", Int32); err != nil || len(l) != 2 {
			t.Errorf("the loose list is %v, %v", l, err)
		}
		if _, err := Required(c, "query", "a", Bool); !errors.Is(err, ErrMissing) {
			t.Errorf("a loose empty required one: %v", err)
		}
	}, Options{LooseParameters: true})
}

func second[T any](_ T, err error) error { return err }

func TestHeadersToo(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("X-Limit", "")
	c := Call{r: r}
	if _, err := Optional(c, "header", "X-Limit", Int32); !errors.Is(err, ErrEmpty) || !c.Given("header", "x-limit") || c.Given("header", "X-Other") {
		t.Errorf("an empty header: %v", err)
	}
}

func TestParameters(t *testing.T) {
	call(t, "/?n=7&bad=x&many=1&many=2&huge=3000000000", func(c Call) {
		if n, err := Optional(c, "query", "n", Int64); err != nil || n == nil || *n != 7 {
			t.Errorf("n is %v, %v", n, err)
		}
		var wrong *ParameterError
		if _, err := Optional(c, "query", "bad", Int64); !errors.As(err, &wrong) || wrong.Name != "bad" || wrong.Value != "x" {
			t.Errorf("bad: %v", err)
		}
		if _, err := Optional(c, "query", "huge", Int32); err == nil {
			t.Error("3000000000 is an int32")
		}
		if many, err := List(c, "many", Int32); err != nil || len(many) != 2 || many[1] != 2 {
			t.Errorf("many is %v, %v", many, err)
		}
	})
}

func TestTextAfterTheBody(t *testing.T) {
	type thing struct{ N int }
	for _, c := range []struct{ body, refused, taken string }{ // "" is no error
		{`{"n":1}`, "", ""},
		{`{"n":1}` + "\n ", "", ""},
		{`{"n":1} x`, "after top-level value", ""},
		{`{"n":1}{"n":2}`, "after top-level value", ""},
		{`{"n":1}` + strings.Repeat(" ", 200), "too large", ""},
		{"", "EOF", "EOF"},
		{" \n", "EOF", "EOF"},
		{`{"n"`, "unexpected end of JSON input", "unexpected EOF"},
		{`{"n":"x"}`, "cannot unmarshal", "cannot unmarshal"},
		{`{"x":"` + strings.Repeat("a", 200) + `"}`, "too large", "too large"},
	} {
		for _, o := range []struct {
			options []Options
			want    string
		}{{nil, c.refused}, {[]Options{{TextAfterBody: true}}, c.taken}} {
			var got thing
			var err error
			Handler(nil, func(_ context.Context, call Call) (Answer, error) {
				got, err = Body[thing](call, 100)
				return Empty(http.StatusNoContent), nil
			}, o.options...).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", strings.NewReader(c.body)))
			if o.want == "" && (err != nil || got.N != 1) || o.want != "" && (err == nil || !strings.Contains(err.Error(), o.want)) {
				t.Errorf("%.20q with %+v: %+v, %v, want %q", c.body, o.options, got, err, o.want)
			}
		}
	}
}

func TestACallWithoutABody(t *testing.T) {
	for _, o := range []Options{{}, {TextAfterBody: true}} {
		for _, body := range []io.Reader{nil, strings.NewReader("")} {
			r, err := http.NewRequest(http.MethodPost, "/", body)
			if err != nil {
				t.Fatal(err)
			}
			Handler(nil, func(_ context.Context, c Call) (Answer, error) {
				if v, err := OptionalBody[int](c, 10); v != nil || err != nil {
					t.Errorf("the optional body is %v, %v", v, err)
				}
				if _, err := Body[int](c, 10); !errors.Is(err, io.EOF) {
					t.Errorf("a missing body: %v", err)
				}
				return Empty(http.StatusNoContent), nil
			}, o).ServeHTTP(httptest.NewRecorder(), r)
		}
	}
}

func TestHowAnAnswerIsWritten(t *testing.T) {
	body := map[string]any{"a": "<&>", "raw": json.RawMessage(`{"b": "<"}`)}
	for _, c := range []struct {
		options []Options
		want    string
	}{
		{nil, `{"a":"\u003c\u0026\u003e","raw":{"b":"\u003c"}}` + "\n"},
		{[]Options{{NoNewline: true}}, `{"a":"\u003c\u0026\u003e","raw":{"b":"\u003c"}}`},
		{[]Options{{PlainHTML: true}}, `{"a":"<&>","raw":{"b":"<"}}` + "\n"},
		{[]Options{{NoNewline: true, PlainHTML: true}}, `{"a":"<&>","raw":{"b":"<"}}`},
	} {
		for status, serve := range map[int]func(context.Context, Call) (Answer, error){
			http.StatusOK:                  func(context.Context, Call) (Answer, error) { return JSON(http.StatusOK, body), nil },
			http.StatusInternalServerError: func(context.Context, Call) (Answer, error) { return Answer{}, errors.New("x") },
		} {
			w := httptest.NewRecorder()
			Handler(func(*http.Request, error) any { return body }, serve, c.options...).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
			if w.Code != status || w.Body.String() != c.want {
				t.Errorf("%+v: %d %q, want %d %q", c.options, w.Code, w.Body, status, c.want)
			}
		}
	}
}

// Over a real connection, as net/http adds a length of its own to small answers.
func TestContentLength(t *testing.T) {
	large := strings.Repeat("a", 10_000)
	answers := map[string]Answer{
		"/large": JSON(http.StatusOK, large),
		"/small": JSON(http.StatusCreated, "a"),
		"/empty": Empty(http.StatusNoContent),
		"/none":  Empty(http.StatusNotFound),
		"/fails": {},
	}
	for _, c := range []struct {
		on     bool
		method string
		path   string
		status int
		length int64
		body   int
	}{
		{true, "GET", "/large", 200, 10_003, 10_003},
		{false, "GET", "/large", 200, -1, 10_003},
		{true, "HEAD", "/large", 200, 10_003, 0},
		{true, "GET", "/small", 201, 4, 4},
		{true, "GET", "/empty", 204, 0, 0},
		{true, "GET", "/none", 404, 0, 0},
		{true, "GET", "/fails", 500, 10_003, 10_003},
	} {
		srv := httptest.NewServer(Handler(func(*http.Request, error) any { return large }, func(_ context.Context, call Call) (Answer, error) {
			return answers[call.r.URL.Path], nil
		}, Options{ContentLength: c.on}))
		req, _ := http.NewRequest(c.method, srv.URL+c.path, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		srv.Close()
		if res.StatusCode != c.status || res.ContentLength != c.length || len(body) != c.body {
			t.Errorf("%+v: %d, length %d, body of %d", c, res.StatusCode, res.ContentLength, len(body))
		}
		if _, stated := res.Header["Content-Length"]; c.status == http.StatusNoContent && stated {
			t.Error("a 204 states a length")
		}
	}
}

func TestAFailureWithoutABody(t *testing.T) {
	w := httptest.NewRecorder()
	Handler(func(*http.Request, error) any { return nil }, func(context.Context, Call) (Answer, error) { return Answer{}, errors.New("x") }).
		ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusInternalServerError || w.Body.Len() != 0 || len(w.Header()) != 0 {
		t.Errorf("%d %q %v", w.Code, w.Body, w.Header())
	}
}

func TestAServiceHasOneOptions(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("two were taken")
		}
	}()
	Handler(nil, nil, Options{}, Options{})
}

func TestAStoredWordTheDocumentLacksIsLogged(t *testing.T) {
	type stored string
	parse := func(s string) (int, error) {
		if s == "KNOWN" {
			return 7, nil
		}
		return 0, &EnumError{Enum: "JobState", Value: s}
	}
	var log strings.Builder
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(before)

	if got := Stored(parse, stored("KNOWN")); got != 7 || log.Len() > 0 {
		t.Errorf("a known word is %d, and logs %q", got, log.String())
	}
	if got := StoredOrNil[int, string](parse, nil); got != nil || log.Len() > 0 {
		t.Errorf("no word is %v, and logs %q", got, log.String())
	}
	word := "GONE"
	if got := StoredOrNil(parse, &word); *got != 0 || !strings.Contains(log.String(), "GONE") || !strings.Contains(log.String(), "JobState") {
		t.Errorf("an unknown word is %d, and logs %q", *got, log.String())
	}
}

func TestAnyCase(t *testing.T) {
	parse := func(s string) (string, error) {
		if s != "OPEN" {
			return "", &EnumError{Enum: "State", Value: s}
		}
		return s, nil
	}
	call(t, "/?a=open&b=shut", func(c Call) {
		read := func(name string) (string, error) {
			v, err := OrZero(c, "query", name, parse)
			return AnyCase(parse, v, err)
		}
		if v, err := read("a"); v != "OPEN" || err != nil {
			t.Errorf("a is %q, %v", v, err)
		}
		if _, err := read("b"); err == nil {
			t.Error("shut is a state")
		}
		if v, err := read("absent"); v != "" || err != nil {
			t.Errorf("absent is %q, %v", v, err)
		}
	})
}

func TestAnOperationWithoutRolesIsNotRegistered(t *testing.T) {
	op := Operation{ID: "getThing"}
	require := func(...string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler { return next }
	}
	if Roles(require, map[Operation][]string{op: {"a"}})(op, http.NotFoundHandler()) == nil {
		t.Error("an operation with roles has no handler")
	}
	defer func() {
		if recover() == nil {
			t.Error("an operation without roles was registered")
		}
	}()
	Roles(require, nil)(op, http.NotFoundHandler())
}
