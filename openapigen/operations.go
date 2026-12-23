package main

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

var methods = []string{"get", "put", "post", "delete", "options", "head", "patch", "trace"}

// wildcard is a name http.ServeMux takes between braces.
var wildcard = regexp.MustCompile(`^[\pL_][\pL\p{Nd}_]*$`)

type tagged struct {
	tag, name          string
	methods, registers strings.Builder
}

// operations writes, for each tag, an interface with a method per operation
// and the function that registers them, and for each operation its call and
// its answer.
func (g *generator) operations() {
	if get(g.root, "webhooks") != nil {
		g.fail(get(g.root, "webhooks"), "webhooks are not generated")
	}
	var all []*tagged
	taken := map[string]string{}
	for path, item := range pairs(get(g.root, "paths")) {
		if err := only(item, slices.Concat(methods, []string{"parameters", "summary", "description", "servers"})...); err != nil {
			g.fail(item, "the path %s %v", path, err)
		}
		for method, op := range pairs(item) {
			if !slices.Contains(methods, method) {
				continue
			}
			id := str(get(op, "operationId"))
			if id == "" {
				g.fail(op, "%s %s has no operationId", method, path)
				continue
			}
			if err := only(op, "operationId", "summary", "description", "tags", "parameters", "requestBody", "responses", "security", "deprecated", "servers", "externalDocs"); err != nil {
				g.fail(op, "the operation %s %v", id, err)
			}
			if mark := get(op, "x-qits-in-subtree"); mark != nil {
				if err := g.inSubtree(method, path, mark); err != nil {
					g.fail(op, "the operation %s %v", id, err)
				}
				continue
			}
			tag := "Default"
			if tags := items(get(op, "tags")); len(tags) > 0 {
				tag = tags[0].Value
			}
			i := slices.IndexFunc(all, func(t *tagged) bool { return t.tag == tag })
			if i < 0 {
				i = len(all)
				all = append(all, &tagged{tag: tag, name: exported(tag)})
			}
			g.operation(all[i], g.takeIn(taken, exported(id), op, "the operation "+id), id, method, path, item, op)
		}
	}
	for _, t := range all {
		endpoints := g.take(t.name+"Endpoints", g.root, "the tag "+t.tag)
		register := g.take("Register"+t.name, g.root, "the registration of the tag "+t.tag)
		g.registers = append(g.registers, register)
		g.imports[runtimePath()] = true
		fmt.Fprintf(&g.out, `// %[1]s are the operations of the tag %[2]s.
type %[1]s interface {
%[3]s}

// %[4]s registers them on mux, each behind gate. fail is the body of a 500.
// options, one at most, say how calls are read and answers written.
func %[4]s(mux apicall.Mux, h %[1]s, gate apicall.Gate, fail apicall.Failure, options ...apicall.Options) {
%[5]s}

`, endpoints, strings.Join(strings.Fields(t.tag), " "), t.methods.String(), register, t.registers.String())
	}
}

// inSubtree says why no handler of a subtree can serve the operation. One that
// does tells it apart itself, so nothing is generated for the operation.
func (g *generator) inSubtree(method, path string, mark *yaml.Node) error {
	if mark.Tag != "!!str" || strings.TrimSpace(mark.Value) == "" {
		return errors.New("needs a reason as its x-qits-in-subtree")
	}
	for subtree, served := range pairs(get(g.root, "x-qits-subtrees")) {
		if strings.HasSuffix(subtree, "/") && strings.HasPrefix(path, subtree) && get(served, method) != nil {
			return nil
		}
	}
	return fmt.Errorf("lies in no subtree of x-qits-subtrees that serves %s", strings.ToUpper(method))
}

func (g *generator) operation(t *tagged, name, id, method, path string, item, op *yaml.Node) {
	parameters := g.parameters(name, item, op)
	pattern, err := route(method, path, parameters)
	if err != nil {
		g.fail(op, "the operation %s %v", id, err)
	}
	g.patterns = append(g.patterns, pattern)
	variable := g.take("Op"+name, op, "the operation "+id)
	fmt.Fprintf(&g.out, "// %s is the operation %s.\nvar %s = apicall.Operation{ID: %q, Pattern: %q}\n\n", variable, id, variable, id, pattern)
	fmt.Fprintf(&t.methods, "// %s answers %s %s.\n%s", name, strings.ToUpper(method), path, comment(str(get(op, "summary"))))

	if mark := get(op, "x-qits-raw"); mark != nil {
		if mark.Tag != "!!str" || strings.TrimSpace(mark.Value) == "" {
			g.fail(mark, "the operation %s needs a reason as its x-qits-raw", id)
		}
		g.imports["net/http"] = true
		fmt.Fprintf(&t.methods, "// It is raw: %s\n%s(w http.ResponseWriter, r *http.Request)\n", strings.Join(strings.Fields(mark.Value), " "), name)
		fmt.Fprintf(&t.registers, "mux.Handle(%[1]s.Pattern, gate(%[1]s, http.HandlerFunc(h.%[2]s)))\n", variable, name)
		return
	}
	call := g.take(name+"Call", op, "the call of "+id)
	fmt.Fprintf(&g.out, "// %[1]s is a call of %[2]s.\ntype %[1]s struct{ is%[1]s apicall.Call }\n\n", call, id)
	accessors := map[string]string{}
	for _, p := range parameters {
		g.accessor(call, p, accessors)
	}
	g.requestBody(call, name, op, accessors)
	answer := g.answers(name, id, op)
	g.imports["context"] = true
	fmt.Fprintf(&t.methods, "%s(ctx context.Context, call %s) (%s, error)\n", name, call, answer)
	fmt.Fprintf(&t.registers, `mux.Handle(%[1]s.Pattern, gate(%[1]s, apicall.Handler(fail, func(ctx context.Context, c apicall.Call) (apicall.Answer, error) {
	a, err := h.%[2]s(ctx, %[3]s{c})
	return a.is%[4]s, err
}, options...)))
`, variable, name, call, answer)
}

type parameter struct {
	name, in string
	node     *yaml.Node
	typeName string // of an enum it declares
	required bool
}

// component is what a $ref to components/section names.
func (g *generator) resolveRef(n *yaml.Node, section string) (node *yaml.Node, name string) {
	link := str(get(n, "$ref"))
	if link == "" {
		return n, ""
	}
	name, ok := strings.CutPrefix(link, "#/components/"+section+"/")
	node = get(get(get(g.root, "components"), section), name)
	if !ok || node == nil {
		g.fail(n, "%s is not among the document's %s", link, section)
		return nil, name
	}
	return node, name
}

// parameters are the operation's, and those of its path it does not replace.
func (g *generator) parameters(operation string, at ...*yaml.Node) []parameter {
	var out []parameter
	for _, n := range at {
		for _, p := range items(get(n, "parameters")) {
			node, sharedName := g.resolveRef(p, "parameters")
			if node == nil {
				continue
			}
			q := parameter{name: str(get(node, "name")), in: str(get(node, "in")), node: node, required: str(get(node, "required")) == "true"}
			q.typeName = operation + exported(q.name)
			if sharedName != "" {
				q.typeName = exported(sharedName)
			}
			if i := slices.IndexFunc(out, func(o parameter) bool { return o.name == q.name && o.in == q.in }); i >= 0 {
				out[i] = q
			} else {
				out = append(out, q)
			}
		}
	}
	return out
}

// route is the operation's http.ServeMux pattern.
func route(method, path string, parameters []parameter) (string, error) {
	var named []string
	segments := strings.Split(path, "/")
	for i, s := range segments {
		if !strings.ContainsAny(s, "{}") {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(s, "{"), "}")
		if "{"+name+"}" != s || !wildcard.MatchString(name) {
			return "", fmt.Errorf("has the path segment %s, which http.ServeMux cannot route; serve it as a subtree (x-qits-subtrees)", s)
		}
		named = append(named, name)
		p := slices.IndexFunc(parameters, func(p parameter) bool { return p.in == "path" && p.name == name })
		if p < 0 {
			return "", fmt.Errorf("has no path parameter %s", name)
		}
		if str(get(parameters[p].node, "x-qits-rest")) == "true" {
			if i != len(segments)-1 {
				return "", fmt.Errorf("has the x-qits-rest parameter %s before the path's end", name)
			}
			segments[i] = "{" + name + "...}"
		}
	}
	for _, p := range parameters {
		if p.in == "path" && !slices.Contains(named, p.name) {
			return "", fmt.Errorf("has the path parameter %s, which is not in its path", p.name)
		}
	}
	path = strings.Join(segments, "/")
	if strings.HasSuffix(path, "/") {
		path += "{$}" // the path itself, not what is below it
	}
	return strings.ToUpper(method) + " " + path, nil
}

// typed is typeOf for a schema of a shared component, declared once.
func (g *generator) typed(schema *yaml.Node, name string) goType {
	if t, ok := g.shared[schema]; ok && schema != nil {
		return t
	}
	t := g.typeOf(schema, name)
	g.shared[schema] = t
	return t
}

var parsers = map[string]string{"int32": "apicall.Int32", "int64": "apicall.Int64", "float32": "apicall.Float32",
	"float64": "apicall.Float64", "bool": "apicall.Bool", "time.Time": "apicall.Time"}

// accessor writes the method of call that reads the parameter p.
func (g *generator) accessor(call string, p parameter, taken map[string]string) {
	method := g.takeIn(taken, exported(p.name), p.node, "the parameter "+p.name+" of "+call)
	if !slices.Contains([]string{"path", "query", "header"}, p.in) || get(p.node, "schema") == nil {
		g.fail(p.node, "the parameter %s of %s is not read: only path, query and header parameters with a schema are", p.name, call)
		return
	}
	schema := get(p.node, "schema")
	t := g.typed(schema, p.typeName)
	item, form := t, t.under.form
	if form == list {
		schema = t.under.of
		item = g.typed(schema, p.typeName+"Item")
		if p.in != "query" || str(get(p.node, "explode")) == "false" {
			g.fail(p.node, "the parameter %s of %s is a list, which only a repeated query parameter is", p.name, call)
			return
		}
	}
	parser := parsers[item.under.expr]
	switch {
	case item.under.form == enum:
		parser = "Parse" + g.enumName(schema, item.expr)
	case item.under.form != plain:
		g.fail(p.node, "the parameter %s of %s is neither a string, a number, a boolean nor a list of them", p.name, call)
		return
	}
	about := comment(method + " is the " + p.in + " parameter " + p.name + ". " + str(get(p.node, "description")))
	head := fmt.Sprintf("%sfunc (c %s) %s() ", about, call, method)
	from := fmt.Sprintf("(c.is%s, %q, %q, %s)", call, p.in, p.name, parser)
	expr := g.uses(item.expr)
	switch {
	case form == list && parser == "":
		fmt.Fprintf(&g.out, "%s[]%s { return c.is%s.Texts(%q) }\n\n", head, expr, call, p.name)
	case form == list:
		fmt.Fprintf(&g.out, "%s([]%s, error) { return apicall.List(c.is%s, %q, %s) }\n\n", head, expr, call, p.name, parser)
	case parser == "":
		fmt.Fprintf(&g.out, "%s%s { return c.is%s.Text(%q, %q) }\n\n", head, expr, call, p.in, p.name)
		if !p.required && p.in != "path" {
			has := g.takeIn(taken, "Has"+method, p.node, "whether "+call+" has "+p.name)
			fmt.Fprintf(&g.out, "// %s reports whether the call has the parameter %s, be it empty.\nfunc (c %s) %s() bool { return c.is%s.Given(%q, %q) }\n\n",
				has, p.name, call, has, call, p.in, p.name)
		}
	case p.required || p.in == "path":
		fmt.Fprintf(&g.out, "%s(%s, error) { return apicall.Required%s }\n\n", head, expr, from)
	case item.under.form == enum:
		fmt.Fprintf(&g.out, "%s(%s, error) { return apicall.OrZero%s }\n\n", head, expr, from)
	default:
		fmt.Fprintf(&g.out, "%s(*%s, error) { return apicall.Optional%s }\n\n", head, expr, from)
	}
}

// enumName is the enum that schema comes to, through references.
func (g *generator) enumName(schema *yaml.Node, name string) string {
	for range 50 {
		r, err := read(schema)
		if err != nil {
			break
		}
		switch r.form {
		case ref:
			name, schema = exported(r.target), get(g.schemas, r.target)
		case alias:
			schema = r.of
		default:
			return name
		}
	}
	return name
}

// jsonSchema is the schema of content, which must be JSON.
func jsonSchema(content *yaml.Node) (*yaml.Node, error) {
	var schema *yaml.Node
	for media, m := range pairs(content) {
		base, _, _ := strings.Cut(media, ";")
		if base != "application/json" && !strings.HasSuffix(base, "+json") {
			return nil, fmt.Errorf("is %s, not JSON; give the operation an x-qits-raw with the reason", media)
		}
		s := get(m, "schema")
		if s == nil {
			return nil, errors.New("has no schema")
		}
		if schema != nil && !same(schema, s) {
			return nil, errors.New("has a schema of its own per media type")
		}
		schema = s
	}
	return schema, nil
}

func (g *generator) requestBody(call, name string, op *yaml.Node, taken map[string]string) {
	if get(op, "requestBody") == nil {
		return
	}
	body, sharedName := g.resolveRef(get(op, "requestBody"), "requestBodies")
	if body == nil {
		return
	}
	schema, err := jsonSchema(get(body, "content"))
	if err == nil && schema == nil {
		err = errors.New("has no content")
	}
	if err != nil {
		g.fail(body, "the body of %s %v", name, err)
		return
	}
	typeName := name + "Body"
	if sharedName != "" {
		typeName = exported(sharedName)
	}
	t := g.typed(schema, typeName)
	g.takeIn(taken, "Body", body, "the body of "+name)
	g.takeIn(taken, "ContentType", body, "the content type of "+name)
	expr := g.uses(pointed(t))
	result, reader := expr, "Body"
	if str(get(body, "required")) != "true" {
		result, reader = "*"+expr, "OptionalBody"
	}
	fmt.Fprintf(&g.out, `// Body is the call's body, of at most limit bytes.
func (c %[1]s) Body(limit int64) (%[2]s, error) { return apicall.%[3]s[%[4]s](c.is%[1]s, limit) }

// ContentType is the header of that name.
func (c %[1]s) ContentType() string { return c.is%[1]s.ContentType() }

`, call, result, reader, expr)
}

// answers writes the operation's answer type and what makes one: a function
// for each status and body of the document.
func (g *generator) answers(name, id string, op *yaml.Node) string {
	answer := g.take(name+"Answer", op, "the answer of "+id)
	fmt.Fprintf(&g.out, `// %[1]s is an answer of %[2]s. Only the functions below make one.
type %[1]s struct{ is%[1]s apicall.Answer }

// With is a with the header name set to value.
func (a %[1]s) With(name, value string) %[1]s { return %[1]s{a.is%[1]s.With(name, value)} }

`, answer, id)
	found := 0
	for status, response := range pairs(get(op, "responses")) {
		code, err := strconv.Atoi(status)
		if err != nil || code < 100 || code > 599 {
			g.fail(response, "the operation %s has the answer %s, which is no single status", id, status)
			continue
		}
		found++
		about := strings.Join(strings.Fields(str(get(response, "description"))), " ")
		response, sharedName := g.resolveRef(response, "responses")
		if response == nil {
			continue
		}
		schema, err := jsonSchema(get(response, "content"))
		if err != nil {
			g.fail(response, "the answer %s of %s %v", status, id, err)
			continue
		}
		maker := name + status
		if empty := get(response, "x-qits-empty"); empty != nil {
			if schema == nil || empty.Tag != "!!str" || strings.TrimSpace(empty.Value) == "" {
				g.fail(empty, "the answer %s of %s needs a body beside its x-qits-empty, and the mark says when there is none", status, id)
				continue
			}
			bare := g.take(maker+"Empty", response, "the bare answer "+status+" of "+id)
			fmt.Fprintf(&g.out, "%sfunc %s() %s { return %s{apicall.Empty(%d)} }\n\n",
				comment(bare+" answers "+status+" without a body: "+empty.Value), bare, answer, answer, code)
		}
		if schema == nil {
			g.take(maker, response, "the answer "+status+" of "+id)
			fmt.Fprintf(&g.out, "%sfunc %s() %s { return %s{apicall.Empty(%d)} }\n\n", comment(maker+" answers "+status+". "+about), maker, answer, answer, code)
			continue
		}
		typeName := maker + "Body"
		if sharedName != "" {
			typeName = exported(sharedName)
		}
		bodies := []*yaml.Node{schema}
		choice := slices.Concat(items(get(schema, "oneOf")), items(get(schema, "anyOf")))
		if _, err := read(schema); err != nil && len(choice) > 1 && only(schema, slices.Concat(descriptive, []string{"oneOf", "anyOf", "discriminator"})...) == nil {
			bodies = choice // one function per body
		}
		for i, b := range bodies {
			bodyName, m := typeName, maker
			if len(bodies) > 1 {
				bodyName += strconv.Itoa(i + 1)
			}
			t := g.typed(b, bodyName)
			if len(bodies) > 1 {
				m += "As" + exported(t.expr)
			}
			g.take(m, response, "the answer "+status+" of "+id)
			fmt.Fprintf(&g.out, "%sfunc %s(body %s) %s { return %s{apicall.JSON(%d, body)} }\n\n",
				comment(m+" answers "+status+". "+about), m, g.uses(pointed(t)), answer, answer, code)
		}
	}
	if found == 0 {
		g.fail(op, "the operation %s has no answers", id)
	}
	return answer
}
