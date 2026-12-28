package telemetry

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"

	"go.opentelemetry.io/otel/attribute"
)

var (
	stringerType     = reflect.TypeFor[fmt.Stringer]()
	errorType        = reflect.TypeFor[error]()
	attrValueType    = reflect.TypeFor[attribute.Value]()
	attrValuePtrType = reflect.TypeFor[*attribute.Value]()
)

// plainHandler wraps an otelslog handler so named primitive types and
// fmt.Stringer values (such as UUIDs) are normalized to plain slog values
// before otelslog converts them. Records whose attributes are already plain
// pass straight through without copying or allocating.
type plainHandler struct {
	next slog.Handler
}

func (h plainHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h plainHandler) Handle(ctx context.Context, r slog.Record) error {
	n := r.NumAttrs()
	if n == 0 {
		return h.next.Handle(ctx, r)
	}
	dirty := false
	r.Attrs(func(a slog.Attr) bool {
		if needsPlain(a) {
			dirty = true
			return false
		}
		return true
	})
	if !dirty {
		return h.next.Handle(ctx, r)
	}

	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	if n <= 5 {
		r.Attrs(func(a slog.Attr) bool {
			p, _ := plainAttr(a)
			out.AddAttrs(p)
			return true
		})
	} else {
		attrs := make([]slog.Attr, 0, n)
		r.Attrs(func(a slog.Attr) bool {
			p, _ := plainAttr(a)
			attrs = append(attrs, p)
			return true
		})
		out.AddAttrs(attrs...)
	}
	return h.next.Handle(ctx, out)
}

func (h plainHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	var plain []slog.Attr
	for i, a := range attrs {
		p, changed := plainAttr(a)
		if changed {
			if plain == nil {
				plain = make([]slog.Attr, len(attrs))
				copy(plain, attrs[:i])
			}
			plain[i] = p
		} else if plain != nil {
			plain[i] = a
		}
	}
	if plain != nil {
		return plainHandler{next: h.next.WithAttrs(plain)}
	}
	return plainHandler{next: h.next.WithAttrs(attrs)}
}

func (h plainHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return plainHandler{next: h.next.WithGroup(name)}
}

func needsPlain(a slog.Attr) bool {
	switch a.Value.Kind() {
	case slog.KindAny:
		return valueNeedsPlain(a.Value.Any())
	case slog.KindGroup:
		for _, g := range a.Value.Group() {
			if needsPlain(g) {
				return true
			}
		}
		return false
	case slog.KindLogValuer:
		return true
	default:
		return false
	}
}

func valueNeedsPlain(x any) bool {
	switch x.(type) {
	case nil, error, []byte, attribute.Value, *attribute.Value,
		[]string, []int, []int64, []uint64, []float64, []bool:
		return false
	}
	if _, ok := x.(fmt.Stringer); ok {
		return true
	}
	t := reflect.TypeOf(x)
	if t == nil {
		return false
	}
	return typeNeedsPlain(t)
}

func typeNeedsPlain(t reflect.Type) bool {
	for range 8 {
		if t == attrValueType || t == attrValuePtrType || t.Implements(errorType) {
			return false
		}
		if t.Implements(stringerType) {
			return true
		}
		switch t.Kind() {
		case reflect.String, reflect.Bool,
			reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
			reflect.Float32, reflect.Float64:
			return t.PkgPath() != ""
		case reflect.Pointer:
			t = t.Elem()
			continue
		case reflect.Slice, reflect.Array:
			elem := t.Elem()
			if elem == attrValueType || elem == attrValuePtrType || elem.Implements(errorType) {
				return false
			}
			if elem.Implements(stringerType) {
				return true
			}
			return isNamedPrimitive(elem)
		default:
			return false
		}
	}
	return false
}

func isNamedPrimitive(t reflect.Type) bool {
	if t.PkgPath() == "" {
		return false
	}
	switch t.Kind() {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return true
	default:
		return false
	}
}

func plainAttr(a slog.Attr) (slog.Attr, bool) {
	resolved := false
	v := a.Value
	if v.Kind() == slog.KindLogValuer {
		v = v.Resolve()
		resolved = true
	}
	switch v.Kind() {
	case slog.KindGroup:
		group := v.Group()
		var plain []slog.Attr
		for i, g := range group {
			p, changed := plainAttr(g)
			if changed {
				if plain == nil {
					plain = make([]slog.Attr, len(group))
					copy(plain, group[:i])
				}
				plain[i] = p
			} else if plain != nil {
				plain[i] = g
			}
		}
		if plain != nil {
			return slog.Attr{Key: a.Key, Value: slog.GroupValue(plain...)}, true
		}
		if resolved {
			return slog.Attr{Key: a.Key, Value: v}, true
		}
		return a, false
	case slog.KindAny:
		if pv, changed := plainValue(v.Any()); changed {
			return slog.Attr{Key: a.Key, Value: pv}, true
		}
		if resolved {
			return slog.Attr{Key: a.Key, Value: v}, true
		}
		return a, false
	default:
		if resolved {
			return slog.Attr{Key: a.Key, Value: v}, true
		}
		return a, false
	}
}

func plainValue(x any) (slog.Value, bool) {
	return plainValueDepth(x, 0)
}

func plainValueDepth(x any, depth int) (slog.Value, bool) {
	switch v := x.(type) {
	case nil, error, []byte, attribute.Value, *attribute.Value,
		[]string, []int, []int64, []uint64, []float64, []bool:
		return slog.AnyValue(v), false
	case fmt.Stringer:
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Pointer && rv.IsNil() {
			return slog.AnyValue(nil), true
		}
		return slog.StringValue(v.String()), true
	}

	rv := reflect.ValueOf(x)
	if !rv.IsValid() {
		return slog.AnyValue(nil), false
	}
	switch rv.Kind() {
	case reflect.String:
		if rv.Type().PkgPath() == "" {
			return slog.AnyValue(x), false
		}
		return slog.StringValue(rv.String()), true
	case reflect.Bool:
		if rv.Type().PkgPath() == "" {
			return slog.AnyValue(x), false
		}
		return slog.BoolValue(rv.Bool()), true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if rv.Type().PkgPath() == "" {
			return slog.AnyValue(x), false
		}
		return slog.Int64Value(rv.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if rv.Type().PkgPath() == "" {
			return slog.AnyValue(x), false
		}
		return slog.Uint64Value(rv.Uint()), true
	case reflect.Float32, reflect.Float64:
		if rv.Type().PkgPath() == "" {
			return slog.AnyValue(x), false
		}
		return slog.Float64Value(rv.Float()), true
	case reflect.Pointer:
		if rv.IsNil() || depth >= 8 {
			return slog.AnyValue(nil), false
		}
		if pv, changed := plainValueDepth(rv.Elem().Interface(), depth+1); changed {
			return pv, true
		}
		return slog.AnyValue(x), false
	case reflect.Slice, reflect.Array:
		elem := rv.Type().Elem()
		if elem == attrValueType || elem == attrValuePtrType || elem.Implements(errorType) {
			return slog.AnyValue(x), false
		}
		if elem.Implements(stringerType) {
			out := make([]string, rv.Len())
			for i := range out {
				e := rv.Index(i)
				if e.Kind() == reflect.Interface {
					if e.IsNil() {
						continue
					}
					e = e.Elem()
				}
				if e.Kind() == reflect.Pointer && e.IsNil() {
					continue
				}
				out[i] = e.Interface().(fmt.Stringer).String()
			}
			return slog.AnyValue(out), true
		}
		if elem.PkgPath() == "" {
			return slog.AnyValue(x), false
		}
		switch elem.Kind() {
		case reflect.String:
			out := make([]string, rv.Len())
			for i := range out {
				out[i] = rv.Index(i).String()
			}
			return slog.AnyValue(out), true
		case reflect.Bool:
			out := make([]bool, rv.Len())
			for i := range out {
				out[i] = rv.Index(i).Bool()
			}
			return slog.AnyValue(out), true
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			out := make([]int64, rv.Len())
			for i := range out {
				out[i] = rv.Index(i).Int()
			}
			return slog.AnyValue(out), true
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
			out := make([]uint64, rv.Len())
			for i := range out {
				out[i] = rv.Index(i).Uint()
			}
			return slog.AnyValue(out), true
		case reflect.Float32, reflect.Float64:
			out := make([]float64, rv.Len())
			for i := range out {
				out[i] = rv.Index(i).Float()
			}
			return slog.AnyValue(out), true
		}
	}
	return slog.AnyValue(x), false
}
