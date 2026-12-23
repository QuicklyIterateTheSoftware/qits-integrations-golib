package apicall

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// call hands the request target to read, as a generated handler would.
func call(t *testing.T, target string, read func(Call)) {
	t.Helper()
	Handler(nil, func(_ context.Context, c Call) (Answer, error) {
		read(c)
		return Empty(http.StatusNoContent), nil
	}).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, target, nil))
}

func TestParameters(t *testing.T) {
	call(t, "/?n=7&bad=x&empty=&blank=+&many=1&many=2&huge=3000000000", func(c Call) {
		if n, err := Optional(c, "query", "n", Int64); err != nil || n == nil || *n != 7 {
			t.Errorf("n is %v, %v", n, err)
		}
		for _, name := range []string{"empty", "blank", "absent"} {
			if n, err := Optional(c, "query", name, Int64); err != nil || n != nil {
				t.Errorf("%s is %v, %v", name, n, err)
			}
			if _, err := Required(c, "query", name, Int64); !errors.Is(err, ErrMissing) {
				t.Errorf("%s, required: %v", name, err)
			}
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

func TestACallWithoutABody(t *testing.T) {
	r, err := http.NewRequest(http.MethodPost, "/", nil)
	if err != nil {
		t.Fatal(err)
	}
	Handler(nil, func(_ context.Context, c Call) (Answer, error) {
		if v, err := OptionalBody[int](c, 10); v != nil || err != nil {
			t.Errorf("the optional body is %v, %v", v, err)
		}
		if _, err := Body[int](c, 10); err == nil {
			t.Error("a missing body is a body")
		}
		return Empty(http.StatusNoContent), nil
	}).ServeHTTP(httptest.NewRecorder(), r)
}

func TestAnyCase(t *testing.T) {
	parse := func(s string) (string, error) {
		if s != "OPEN" {
			return "", &EnumError{Enum: "State", Value: s}
		}
		return s, nil
	}
	call(t, "/?a=+open&b=shut", func(c Call) {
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
