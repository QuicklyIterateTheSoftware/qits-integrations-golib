// Package apicall is what the code openapigen generates runs on (qits-4859):
// a call's parameters and body, an operation's answer, and the registration.
// A service meets it in few places: the Gate and the Failure it hands to a
// generated Register function, and the errors of a call it cannot read.
package apicall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Mux is what operations are registered on; *http.ServeMux and contracts.Mux
// are two.
type Mux interface {
	Handle(pattern string, handler http.Handler)
}

// Operation is one operation of the document. The generated package has a
// variable for each.
type Operation struct {
	ID string
	// Pattern is the route as http.ServeMux takes it: method and path.
	Pattern string
}

// Gate wraps an operation's handler: the roles it needs, and whatever else
// comes before it. It is asked once per operation, when it is registered.
type Gate func(Operation, http.Handler) http.Handler

// Failure is the body of the 500 for an error that is not one of the
// operation's answers: one the handler returned, or an answer that could not
// be written. It logs err. With nil the 500 has no body.
type Failure func(r *http.Request, err error) any

// Options are how a service reads its calls and writes its answers. It states
// them once, to its generated Register functions. The zero value is right for
// a new service; the rest is for one whose callers know it otherwise.
type Options struct {
	// LooseParameters reads a parameter that is no string without the spaces
	// around it, and an empty one ("?limit=") as if it were not given.
	// Without it an empty one is an error, ErrEmpty.
	LooseParameters bool
	// ShortBooleans reads 1 and t as true and 0 and f as false too. It is for a
	// service whose callers could send them before its API was generated, and
	// for no other: without it they are an error, as a stray word must never
	// force or remove anything.
	ShortBooleans bool
	// TextAfterBody takes the first JSON value of a body and leaves what comes
	// after it unread. Without it such a body is an error.
	TextAfterBody bool
	// NoNewline ends an answer with its JSON, not with a newline.
	NoNewline bool
	// PlainHTML writes <, > and & as they are, not as \u003c, \u003e and
	// \u0026.
	PlainHTML bool
	// ContentLength sends every answer that has a body with its Content-Length,
	// so a caller sees when one was cut off. Without it net/http states the
	// length of a small answer and sends a large one in chunks.
	ContentLength bool
}

// one is the options a Register function was given.
func one(options []Options) Options {
	switch len(options) {
	case 0:
		return Options{}
	case 1:
		return options[0]
	}
	panic("apicall: a service has one Options")
}

// Open is the Gate of operations anybody may call.
func Open(_ Operation, next http.Handler) http.Handler { return next }

// Roles is the Gate that lets an operation's roles in, as require does. An
// operation without roles panics when it is registered, which every test that
// starts the service sees.
func Roles(require func(roles ...string) func(http.Handler) http.Handler, roles map[Operation][]string) Gate {
	return func(op Operation, next http.Handler) http.Handler {
		if len(roles[op]) == 0 {
			panic("apicall: the operation " + op.ID + " has no roles")
		}
		return require(roles[op]...)(next)
	}
}

// EnumError is a value the enum of the document lacks.
type EnumError struct{ Enum, Value string }

func (e *EnumError) Error() string {
	return fmt.Sprintf("%q is no value of the enum %s", e.Value, e.Enum)
}

// Stored is the value of the document's enum that word, a text the service
// stores or another service gave it, names: apicall.Stored(apigen.ParseState,
// row.State). One the document lacks is no value, and an answer with it is an
// HTTP 500, not a word the document does not have. The log names the word and the
// enum: the 500 does not.
func Stored[E any, T ~string](parse func(string) (E, error), word T) E {
	e, err := parse(string(word))
	if err != nil {
		slog.Error("a stored word is not in the API document", "error", err)
	}
	return e
}

// StoredOrNil is Stored, nil for nil.
func StoredOrNil[E any, T ~string](parse func(string) (E, error), word *T) *E {
	if word == nil {
		return nil
	}
	e := Stored(parse, *word)
	return &e
}

// AnyCase takes an enum's parameter in any case: v and err are what the call
// gave, and parse is the enum's.
func AnyCase[T any](parse func(string) (T, error), v T, err error) (T, error) {
	var wrong *EnumError
	if errors.As(err, &wrong) {
		return parse(strings.ToUpper(wrong.Value))
	}
	return v, err
}

// ErrMissing is a required parameter the call lacks, and ErrEmpty one that is
// given without a value and is no string.
var (
	ErrMissing = errors.New("it is missing")
	ErrEmpty   = errors.New("it is empty")
)

// ParameterError is a parameter that is not of its type.
type ParameterError struct {
	In, Name, Value string
	Err             error
}

func (e *ParameterError) Error() string {
	return fmt.Sprintf("the %s parameter %s: %v", e.In, e.Name, e.Err)
}

func (e *ParameterError) Unwrap() error { return e.Err }

// Call is the request behind a generated call type.
type Call struct {
	w       http.ResponseWriter
	r       *http.Request
	options Options
}

// Given reports whether the call has the parameter name of in, be it empty.
func (c Call) Given(in, name string) bool {
	switch in {
	case "path":
		return true
	case "header":
		return len(c.r.Header.Values(name)) > 0
	}
	return c.r.URL.Query().Has(name)
}

// Text is the parameter name of in ("path", "query" or "header"), "" when the
// call lacks it.
func (c Call) Text(in, name string) string {
	switch in {
	case "path":
		return c.r.PathValue(name)
	case "header":
		return c.r.Header.Get(name)
	}
	return c.r.URL.Query().Get(name)
}

// Texts are all values of the query parameter name.
func (c Call) Texts(name string) []string { return c.r.URL.Query()[name] }

// Required is a parameter that must be there.
func Required[T any](c Call, in, name string, parse func(string) (T, error)) (T, error) {
	v, err := Optional(c, in, name, parse)
	if v == nil {
		var none T
		if err == nil {
			err = &ParameterError{In: in, Name: name, Err: ErrMissing}
		}
		return none, err
	}
	return *v, nil
}

// Optional is a parameter, nil when the call lacks it. One that is given and
// empty is ErrEmpty, not nil: see Options.LooseParameters.
func Optional[T any](c Call, in, name string, parse func(string) (T, error)) (*T, error) {
	if !c.Given(in, name) {
		return nil, nil
	}
	return read(c, in, name, c.Text(in, name), parse)
}

// OrZero is Optional, T's zero value when the call lacks the parameter.
func OrZero[T any](c Call, in, name string, parse func(string) (T, error)) (T, error) {
	v, err := Optional(c, in, name, parse)
	if v == nil {
		var none T
		return none, err
	}
	return *v, nil
}

// List is a query parameter that may be given several times.
func List[T any](c Call, name string, parse func(string) (T, error)) ([]T, error) {
	var out []T
	for _, raw := range c.Texts(name) {
		v, err := read(c, "query", name, raw, parse)
		if err != nil {
			return nil, err
		}
		if v != nil {
			out = append(out, *v)
		}
	}
	return out, nil
}

// read is the value of a parameter that is given as raw; nil when the options
// take it for one that is not.
func read[T any](c Call, in, name, raw string, parse func(string) (T, error)) (*T, error) {
	if c.options.LooseParameters {
		if raw = strings.TrimSpace(raw); raw == "" {
			return nil, nil
		}
	}
	if raw == "" {
		return nil, &ParameterError{In: in, Name: name, Err: ErrEmpty}
	}
	text := raw
	if _, isBool := any(*new(T)).(bool); isBool && c.options.ShortBooleans {
		if b, err := strconv.ParseBool(raw); err == nil {
			text = strconv.FormatBool(b)
		}
	}
	v, err := parse(text)
	if err != nil {
		return nil, &ParameterError{In: in, Name: name, Value: raw, Err: err}
	}
	return &v, nil
}

// Int32, Int64, Float32, Float64, Bool and Time read a parameter.
func Int32(s string) (int32, error) {
	n, err := strconv.ParseInt(s, 10, 32)
	return int32(n), err
}

func Int64(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }

func Float32(s string) (float32, error) {
	n, err := strconv.ParseFloat(s, 32)
	return float32(n), err
}

func Float64(s string) (float64, error) { return strconv.ParseFloat(s, 64) }

// Bool is true or false in any case. Nothing else is one: strconv.ParseBool
// would take 1 and t for true.
func Bool(s string) (bool, error) {
	switch strings.ToLower(s) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("%q is neither true nor false", s)
}

func Time(s string) (time.Time, error) { return time.Parse(time.RFC3339Nano, s) }

// ContentType is the header of that name.
func (c Call) ContentType() string { return c.r.Header.Get("Content-Type") }

// Body is the call's JSON body. None is io.EOF, one of more than limit bytes an
// *http.MaxBytesError, and one that is no T the error of encoding/json or an
// *EnumError.
func Body[T any](c Call, limit int64) (T, error) {
	v, err := OptionalBody[T](c, limit)
	if v == nil {
		var none T
		if err == nil {
			err = io.EOF
		}
		return none, err
	}
	return *v, nil
}

// OptionalBody is Body, nil when the call has none.
func OptionalBody[T any](c Call, limit int64) (*T, error) {
	if c.r.Body == nil { // a request a test built
		return nil, nil
	}
	body := http.MaxBytesReader(c.w, c.r.Body, limit)
	var v T
	if c.options.TextAfterBody {
		if err := json.NewDecoder(body).Decode(&v); errors.Is(err, io.EOF) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		return &v, nil
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

// Answer is what a generated answer type holds: a status of the document and
// the body it has there.
type Answer struct {
	status  int
	body    any
	hasBody bool
	header  http.Header
}

// JSON is an answer with a body, Empty one without.
func JSON(status int, body any) Answer { return Answer{status: status, body: body, hasBody: true} }

func Empty(status int) Answer { return Answer{status: status} }

// With is a with the header name set to value.
func (a Answer) With(name, value string) Answer {
	h := a.header.Clone()
	if h == nil {
		h = http.Header{}
	}
	h.Set(name, value)
	a.header = h
	return a
}

// Handler answers with what serve says. The body is encoded before the status
// is sent, so an answer that cannot be written is fail's 500.
func Handler(fail Failure, serve func(context.Context, Call) (Answer, error), options ...Options) http.Handler {
	o := one(options)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, err := serve(r.Context(), Call{w, r, o})
		if err == nil && a.status == 0 {
			err = errors.New("apicall: the handler gave no answer")
		}
		var raw []byte
		if err == nil && a.hasBody {
			raw, err = encode(a.body, o)
		}
		if err != nil {
			body := fail(r, err)
			a = Answer{status: http.StatusInternalServerError, hasBody: body != nil}
			if raw, err = encode(body, o); err != nil {
				raw = []byte(`{}`)
			}
		}
		for name, values := range a.header {
			w.Header()[name] = values
		}
		if !a.hasBody {
			w.WriteHeader(a.status)
			return
		}
		if a.header.Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/json")
		}
		if o.ContentLength {
			w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		}
		w.WriteHeader(a.status)
		_, _ = w.Write(raw)
	})
}

func encode(body any, o Options) ([]byte, error) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(!o.PlainHTML)
	if err := enc.Encode(body); err != nil {
		return nil, err
	}
	if o.NoNewline {
		return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
	}
	return out.Bytes(), nil
}
