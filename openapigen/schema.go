package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// form is what a schema is in Go.
type form int

const (
	raw    form = iota // JSON handed on as it came
	ref                // another component
	alias              // what another schema is: a lone allOf, "this or null"
	enum               // a closed set of strings
	object             // a struct
	list
	dict
	plain // a Go type of its own
)

// shape is how a Go type says that it holds nothing.
type shape int

const (
	text  shape = iota // "" is nothing
	zero               // the zero value is nothing: an enum
	value              // nothing needs a pointer: a number, a bool, a time, a struct
	nils               // nil is nothing: a slice, a map, raw JSON
)

// reading is a schema read on its own, references not followed.
type reading struct {
	form     form
	kind     string // the JSON type, "" when the schema does not say
	nullable bool
	shape    shape
	of       *yaml.Node // alias: the schema it is; list and dict: the values'
	target   string     // ref: the component
	expr     string     // plain: the Go type
}

// Words that describe a value and change no Go type. A caller's own rules
// (pattern, minLength) stay the service's to check.
var descriptive = []string{"title", "description", "example", "examples", "default", "deprecated", "readOnly", "writeOnly", "externalDocs", "$comment", "nullable"}

const schemaRef = "#/components/schemas/"

// read is what the schema n is. What has no Go type is an error.
func read(n *yaml.Node) (reading, error) {
	anything := reading{form: raw, shape: nils}
	if n == nil || n.Tag == "!!bool" && n.Value == "true" {
		return anything, nil
	}
	if n.Kind != yaml.MappingNode {
		return anything, errors.New("is no schema")
	}
	if mark := get(n, "x-qits-raw"); mark != nil {
		if str(mark) != "true" {
			return anything, errors.New("has an x-qits-raw that is not true")
		}
		return anything, nil
	}
	kind, nullable, err := kindOf(n)
	if err != nil {
		return anything, err
	}
	out := reading{kind: kind, nullable: nullable}
	understood := func(words ...string) error { return only(n, slices.Concat(descriptive, []string{"type"}, words)...) }
	has := func(key string) bool { return get(n, key) != nil }

	switch {
	case has("$ref"):
		name, ok := strings.CutPrefix(str(get(n, "$ref")), schemaRef)
		if !ok {
			return out, fmt.Errorf("refers to %q, which is no schema of the document", str(get(n, "$ref")))
		}
		out.form, out.target = ref, name
		return out, understood("$ref")

	case has("oneOf") || has("anyOf"):
		if err := understood("oneOf", "anyOf"); err != nil {
			return out, err
		}
		var one []*yaml.Node
		for _, m := range slices.Concat(items(get(n, "oneOf")), items(get(n, "anyOf"))) {
			if isNull(m) {
				out.nullable = true
			} else {
				one = append(one, m)
			}
		}
		if len(one) != 1 || has("oneOf") && has("anyOf") {
			return out, errors.New("is a union, which has no Go type; mark it x-qits-raw: true to hand its JSON on")
		}
		out.form, out.of = alias, one[0]
		return out, nil

	case has("enum") || has("const"):
		values := enumValues(n)
		found := 0
		for _, v := range values {
			switch v.Tag {
			case "!!null":
				out.nullable = true
			case "!!str":
				found++
			default:
				return out, fmt.Errorf("has the enum value %s, which is no string", v.Value)
			}
		}
		if kind != "" && kind != "string" || found == 0 {
			return out, errors.New("is an enum of something else than strings")
		}
		out.form, out.shape, out.kind = enum, zero, "string"
		return out, understood("enum", "const", "format", "pattern", "minLength", "maxLength")

	case has("properties") || has("allOf"):
		if all := get(n, "allOf"); all != nil && len(all.Content) == 1 && only(n, slices.Concat(descriptive, []string{"type", "allOf"})...) == nil {
			out.form, out.of = alias, all.Content[0]
			return out, nil
		}
		if kind != "" && kind != "object" {
			return out, fmt.Errorf("has properties and is of type %s", kind)
		}
		if more := get(n, "additionalProperties"); more != nil && str(more) != "false" {
			return out, errors.New("has properties and additionalProperties, which no struct holds; mark it x-qits-raw: true")
		}
		out.form, out.shape, out.kind = object, value, "object"
		return out, understood("properties", "required", "allOf", "additionalProperties", "minProperties", "maxProperties")
	}

	goType := func(expr string, s shape) { out.form, out.expr, out.shape = plain, expr, s }
	format := str(get(n, "format"))
	switch kind {
	case "string":
		goType("string", text)
		if format == "date-time" {
			goType("time.Time", value)
		}
		return out, understood("format", "pattern", "minLength", "maxLength", "contentEncoding", "contentMediaType")
	case "integer", "number":
		types := map[string]string{"integer": "int64", "integer/int64": "int64", "integer/int32": "int32",
			"number": "float64", "number/double": "float64", "number/float": "float32"}
		key := strings.TrimSuffix(kind+"/"+format, "/")
		if types[key] == "" {
			return out, fmt.Errorf("has the %s format %q, which has no Go type", kind, format)
		}
		goType(types[key], value)
		return out, understood("format", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf")
	case "boolean":
		goType("bool", value)
		return out, understood()
	case "array":
		out.form, out.shape, out.of = list, nils, get(n, "items")
		return out, understood("items", "minItems", "maxItems", "uniqueItems")
	case "object":
		out.form, out.shape = raw, nils
		if v := get(n, "additionalProperties"); v != nil && v.Kind == yaml.MappingNode && len(v.Content) > 0 {
			out.form, out.of = dict, v
		}
		return out, understood("additionalProperties", "minProperties", "maxProperties")
	case "":
		out.form, out.shape = raw, nils
		return out, understood()
	}
	return out, fmt.Errorf("has the unknown type %q", kind)
}

func enumValues(n *yaml.Node) []*yaml.Node {
	if c := get(n, "const"); c != nil {
		return append(slices.Clone(items(get(n, "enum"))), c)
	}
	return items(get(n, "enum"))
}

func isNull(n *yaml.Node) bool {
	kind, nullable, err := kindOf(n)
	return err == nil && kind == "" && nullable && len(n.Content) == 2
}

// kindOf is n's type besides null, and whether null is one.
func kindOf(n *yaml.Node) (kind string, nullable bool, err error) {
	nullable = str(get(n, "nullable")) == "true"
	types := items(get(n, "type"))
	if t := str(get(n, "type")); t != "" {
		types = []*yaml.Node{get(n, "type")}
	}
	for _, t := range types {
		switch {
		case t.Value == "null":
			nullable = true
		case kind != "":
			return "", false, fmt.Errorf("is of type %s and %s, which has no Go type; mark it x-qits-raw: true", kind, t.Value)
		default:
			kind = t.Value
		}
	}
	return kind, nullable, nil
}
