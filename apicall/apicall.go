// Package apicall is what the code openapigen generates runs on (qits-4859):
// a call's parameters and body, an operation's answer, and the registration.
// A service meets it in few places: the Gate and the Failure it hands to a
// generated Register function, and the errors of a call it cannot read.
package apicall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
// be written. It logs err.
type Failure func(r *http.Request, err error) any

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

// AnyCase takes an enum's parameter in any case: v and err are what the call
// gave, and parse is the enum's.
func AnyCase[T any](parse func(string) (T, error), v T, err error) (T, error) {
	var wrong *EnumError
	if errors.As(err, &wrong) {
		return parse(strings.ToUpper(strings.TrimSpace(wrong.Value)))
	}
	return v, err
}

// ErrMissing is a required parameter the call lacks.
var ErrMissing = errors.New("it is missing")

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
	w http.ResponseWriter
	r *http.Request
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

// Optional is a parameter, nil when the call lacks it or leaves it empty.
func Optional[T any](c Call, in, name string, parse func(string) (T, error)) (*T, error) {
	raw := c.Text(in, name)
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	v, err := parse(raw)
	if err != nil {
		return nil, &ParameterError{In: in, Name: name, Value: raw, Err: err}
	}
	return &v, nil
}

// OrZero is a parameter, T's zero value when the call lacks it.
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
		v, err := parse(raw)
		if err != nil {
			return nil, &ParameterError{In: "query", Name: name, Value: raw, Err: err}
		}
		out = append(out, v)
	}
	return out, nil
}

// Int32, Int64, Float32, Float64, Bool and Time read a parameter.
func Int32(s string) (int32, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 32)
	return int32(n), err
}

func Int64(s string) (int64, error) { return strconv.ParseInt(strings.TrimSpace(s), 10, 64) }

func Float32(s string) (float32, error) {
	n, err := strconv.ParseFloat(strings.TrimSpace(s), 32)
	return float32(n), err
}

func Float64(s string) (float64, error) { return strconv.ParseFloat(strings.TrimSpace(s), 64) }

func Bool(s string) (bool, error) { return strconv.ParseBool(strings.TrimSpace(s)) }

func Time(s string) (time.Time, error) { return time.Parse(time.RFC3339Nano, strings.TrimSpace(s)) }

// ContentType is the header of that name.
func (c Call) ContentType() string { return c.r.Header.Get("Content-Type") }

// Body is the call's JSON body. One of more than limit bytes is an
// *http.MaxBytesError; one that is no T is the error of encoding/json, or an
// *EnumError.
func Body[T any](c Call, limit int64) (T, error) {
	v, err := OptionalBody[T](c, limit)
	if v == nil {
		var none T
		if err == nil {
			err = io.ErrUnexpectedEOF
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
	raw, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, limit))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var v T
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
func Handler(fail Failure, serve func(context.Context, Call) (Answer, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, err := serve(r.Context(), Call{w, r})
		if err == nil && a.status == 0 {
			err = errors.New("apicall: the handler gave no answer")
		}
		var raw []byte
		if err == nil && a.hasBody {
			raw, err = json.Marshal(a.body)
		}
		if err != nil {
			a = Answer{status: http.StatusInternalServerError, hasBody: true}
			if raw, err = json.Marshal(fail(r, err)); err != nil {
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
		w.WriteHeader(a.status)
		_, _ = w.Write(append(raw, '\n'))
	})
}
