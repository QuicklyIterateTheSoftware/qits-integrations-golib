package main

import (
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// A word the service stores and answers as an enum has to be one the document
// has (qits-5174): a word that is not is an HTTP 500 when it is read, and
// nothing before that says so (qits-5146). words follows each text a Parse
// function of the generated code gets back to where it comes from, through the
// Go code and through the columns of the database.

// migrations is where every service has its schema.
const migrations = "migrations"

// reach is a word that can get to a conversion, and the place that names it.
type reach struct {
	word, at string
	via      string // the column it was stored in, "" for none
}

// conversion is a place where a text becomes a value of an enum.
type conversion struct {
	at, enum string
	unknown  []reach // the words the enum lacks
	open     []string
	columns  []string // the columns without a CHECK that bounds them
}

type call struct {
	expr *ast.CallExpr
	in   *types.Info
	next *call
}

// origin is a value that goes into a variable or a field: an expression, or the
// n-th value of a call that gives more than one, or a column of a query's answer.
type origin struct {
	expr   ast.Expr
	info   *types.Info
	result int
	query  []datum
	sql    string // where the query is
}

// A function is known by its object, and a function literal by itself.
type function struct {
	params   []types.Object
	returns  [][]ast.Expr
	results  []types.Object
	info     *types.Info
	variadic bool
}

type flow struct {
	s        *source
	schema   *schema
	info     map[string]*types.Info
	packages map[string]*types.Package
	funcs    map[any]*function
	callers  map[any][]call
	values   []call // the calls of a value of a function type
	origins  map[types.Object][]origin
	owner    map[types.Object]any // of a parameter, the function
	writes   map[column][]origin
	impl     map[*types.Func][]*types.Func
	named    []*types.Named
	enums    map[string][]string
	columns  map[column][]reach
	doing    map[column]bool
	gaps     map[column][]string
}

// Import gives the repository's own packages as they were read here, so that an
// object is the same one in each package.
func (f *flow) Import(path string) (*types.Package, error) {
	if p := f.packages[path]; p != nil {
		return p, nil
	}
	return f.s.importer.Import(path)
}

func (s *source) words() ([]conversion, error) {
	f := &flow{s: s, schema: &schema{tables: map[string][]string{}, checks: map[string]map[string][]lexeme{}},
		info: map[string]*types.Info{}, packages: map[string]*types.Package{}, funcs: map[any]*function{},
		callers: map[any][]call{}, origins: map[types.Object][]origin{}, owner: map[types.Object]any{},
		writes: map[column][]origin{}, impl: map[*types.Func][]*types.Func{}, enums: map[string][]string{},
		columns: map[column][]reach{}, doing: map[column]bool{}, gaps: map[column][]string{}}
	// Each file is named by its version, so they sort in their order.
	files, err := filepath.Glob(filepath.Join(s.root, migrations, "*.sql"))
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	for _, name := range files {
		sql, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		f.schema.migrate(string(sql), migrations+"/"+filepath.Base(name))
	}
	for _, w := range f.schema.writes {
		f.writes[w.col] = append(f.writes[w.col], origin{query: w.values, sql: w.at})
	}

	reached := s.reached()
	parsed := map[string][]*ast.File{}
	for _, path := range s.order {
		p := s.packages[path]
		if !reached[path] || !s.own(p) {
			continue
		}
		var files []*ast.File
		for _, name := range slices.Concat(p.GoFiles, p.CgoFiles) {
			file, err := parser.ParseFile(s.fset, filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
			if err != nil {
				return nil, fmt.Errorf("openapigen: %w", err)
			}
			files = append(files, file)
		}
		info := newInfo()
		conf := types.Config{Importer: f, FakeImportC: true}
		pkg, err := conf.Check(path, s.fset, files, info)
		if err != nil {
			return nil, fmt.Errorf("openapigen: %s does not build: %w", path, err)
		}
		f.packages[path], f.info[path], parsed[path] = pkg, info, files
		for _, name := range pkg.Scope().Names() {
			if t, ok := pkg.Scope().Lookup(name).(*types.TypeName); ok {
				if n, ok := t.Type().(*types.Named); ok {
					f.named = append(f.named, n)
				}
			}
		}
	}
	for path, files := range parsed {
		for _, file := range files {
			if s.packages[path].Dir == filepath.Join(s.root, generatedDir) {
				f.enumsOf(file, f.info[path])
				continue
			}
			f.read(file, f.info[path])
		}
	}
	for _, c := range f.values {
		for _, to := range f.functions(c.expr.Fun, c.in, 0) {
			f.callers[to] = append(f.callers[to], c)
		}
	}
	var out []conversion
	for path, files := range parsed {
		if s.packages[path].Dir == filepath.Join(s.root, generatedDir) {
			continue
		}
		for _, file := range files {
			out = append(out, f.conversions(file, f.info[path])...)
		}
	}
	slices.SortFunc(out, func(a, b conversion) int { return strings.Compare(a.at+a.enum, b.at+b.enum) })
	return out, nil
}

// enumsOf reads the words of each generated Parse function.
func (f *flow) enumsOf(file *ast.File, info *types.Info) {
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Parse") {
			continue
		}
		words := []string{}
		ast.Inspect(fn, func(n ast.Node) bool {
			if c, ok := n.(*ast.CaseClause); ok {
				for _, e := range c.List {
					if v := info.Types[e].Value; v != nil && v.Kind() == constant.String {
						words = append(words, constant.StringVal(v))
					}
				}
			}
			return true
		})
		f.enums[strings.TrimPrefix(fn.Name.Name, "Parse")] = words
	}
}

func (f *flow) into(o types.Object, from origin) {
	if o != nil {
		f.origins[origOf(o)] = append(f.origins[origOf(o)], from)
	}
}

func origOf(o types.Object) types.Object {
	switch o := o.(type) {
	case *types.Var:
		return o.Origin()
	case *types.Func:
		return o.Origin()
	}
	return o
}

// target is the variable or field that e, assigned to, stands for.
func target(e ast.Expr, info *types.Info) types.Object {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		if o := info.Defs[e]; o != nil {
			return o
		}
		return info.Uses[e]
	case *ast.SelectorExpr:
		return info.Uses[e.Sel]
	case *ast.IndexExpr:
		return target(e.X, info)
	case *ast.StarExpr:
		return target(e.X, info)
	case *ast.UnaryExpr:
		return target(e.X, info)
	}
	return nil
}

func (f *flow) read(file *ast.File, info *types.Info) {
	assign := func(to, from []ast.Expr) {
		for i, t := range to {
			switch {
			case len(from) == len(to):
				f.into(target(t, info), origin{expr: from[i], info: info})
			case len(from) == 1:
				f.into(target(t, info), origin{expr: from[0], info: info, result: i})
			}
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			obj, _ := info.Defs[n.Name].(*types.Func)
			if obj == nil || n.Body == nil {
				return true
			}
			f.function(obj, n.Type, n.Body, info)
		case *ast.FuncLit:
			f.function(n, n.Type, n.Body, info)
		case *ast.AssignStmt:
			assign(n.Lhs, n.Rhs)
		case *ast.ValueSpec:
			names := make([]ast.Expr, len(n.Names))
			for i, id := range n.Names {
				names[i] = id
			}
			assign(names, n.Values)
		case *ast.RangeStmt:
			if n.Value != nil {
				f.into(target(n.Value, info), origin{expr: n.X, info: info})
			}
			if n.Key != nil {
				if _, isMap := under(info.Types[n.X].Type).(*types.Map); isMap {
					f.into(target(n.Key, info), origin{expr: n.X, info: info, result: keys})
				}
			}
		case *ast.CompositeLit:
			t := under(info.Types[n].Type)
			if p, ok := t.(*types.Pointer); ok {
				t = under(p.Elem())
			}
			st, ok := t.(*types.Struct)
			if !ok {
				return true
			}
			for i, e := range n.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					f.into(info.Uses[kv.Key.(*ast.Ident)], origin{expr: kv.Value, info: info})
				} else if i < st.NumFields() {
					f.into(st.Field(i), origin{expr: e, info: info})
				}
			}
		case *ast.CallExpr:
			f.call(n, info)
		}
		return true
	})
}

// keys as an origin's result asks for a map's keys.
const keys = -1

func under(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	return t.Underlying()
}

func (f *flow) function(of any, t *ast.FuncType, body *ast.BlockStmt, info *types.Info) {
	fn := &function{info: info}
	if s, ok := info.Types[t].Type.(*types.Signature); ok {
		fn.variadic = s.Variadic()
	}
	f.funcs[of] = fn
	for _, list := range t.Params.List {
		for _, n := range list.Names {
			p := info.Defs[n]
			fn.params = append(fn.params, p)
			if p != nil {
				f.owner[p] = of
			}
		}
		if len(list.Names) == 0 {
			fn.params = append(fn.params, nil)
		}
	}
	if t.Results != nil {
		for _, list := range t.Results.List {
			for _, n := range list.Names {
				fn.results = append(fn.results, info.Defs[n])
			}
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			fn.returns = append(fn.returns, n.Results)
		}
		return true
	})
}

// functions are what a value of a function type can be.
func (f *flow) functions(e ast.Expr, info *types.Info, depth int) (out []any) {
	if depth > 4 {
		return nil
	}
	var o types.Object
	switch e := ast.Unparen(e).(type) {
	case *ast.FuncLit:
		return []any{e}
	case *ast.Ident:
		o = info.Uses[e]
	case *ast.SelectorExpr:
		o = info.Uses[e.Sel]
	}
	if o = origOf(o); o == nil {
		return nil
	}
	if fn, ok := o.(*types.Func); ok {
		for _, b := range f.bodies(fn) {
			out = append(out, b)
		}
		return out
	}
	for _, from := range f.origins[o] {
		if from.expr != nil && from.result == 0 {
			out = append(out, f.functions(from.expr, from.info, depth+1)...)
		}
	}
	if of := f.owner[o]; of != nil {
		i := slices.Index(f.funcs[of].params, o)
		for _, c := range f.callers[of] {
			if i < len(c.expr.Args) {
				out = append(out, f.functions(c.expr.Args[i], c.in, depth+1)...)
			}
		}
	}
	return out
}

// callee is the function or method a call names, nil for a value of a function type.
func callee(n *ast.CallExpr, info *types.Info) *types.Func {
	fun := ast.Unparen(n.Fun)
	switch i := fun.(type) {
	case *ast.IndexExpr:
		fun = i.X
	case *ast.IndexListExpr:
		fun = i.X
	}
	var o types.Object
	switch e := fun.(type) {
	case *ast.Ident:
		o = info.Uses[e]
	case *ast.SelectorExpr:
		o = info.Uses[e.Sel]
	}
	fn, _ := o.(*types.Func)
	if fn == nil {
		return nil
	}
	return fn.Origin()
}

func (f *flow) call(n *ast.CallExpr, info *types.Info) {
	fn := callee(n, info)
	if fn == nil {
		if tv := info.Types[ast.Unparen(n.Fun)]; !tv.IsType() && !tv.IsBuiltin() {
			f.values = append(f.values, call{expr: n, in: info})
		}
		return
	}
	for _, to := range f.bodies(fn) {
		f.callers[to] = append(f.callers[to], call{expr: n, in: info})
	}
	if fn.Name() == "Scan" {
		sql, at, ok := f.queryOf(n.Fun, info, 0)
		if !ok {
			return
		}
		for i, o := range f.schema.statement(tokens(sql), nil, nil) {
			if i < len(n.Args) {
				f.into(target(n.Args[i], info), origin{query: o.values, sql: at})
			}
		}
		return
	}
	// db.Exec(ctx, sql, args...): what it writes, and with which arguments.
	for i, a := range n.Args {
		sql, ok := constText(a, info)
		if !ok {
			continue
		}
		ts := tokens(sql)
		if !starts(ts, "insert") && !starts(ts, "update") && !starts(ts, "with") {
			return
		}
		at := f.place(a, info)
		f.schema.statement(ts, nil, func(c column, vs []datum) {
			for _, v := range vs {
				if v.param == 0 {
					f.writes[c] = append(f.writes[c], origin{query: []datum{v}, sql: at})
				} else if j := i + v.param; j < len(n.Args) {
					f.writes[c] = append(f.writes[c], origin{expr: n.Args[j], info: info})
				}
			}
		})
		return
	}
}

// bodies are what a call of fn can run: fn, or what implements it for an
// interface's method.
func (f *flow) bodies(fn *types.Func) []*types.Func {
	recv := fn.Signature().Recv()
	if recv == nil || !types.IsInterface(recv.Type()) {
		return []*types.Func{fn}
	}
	if known, ok := f.impl[fn]; ok {
		return known
	}
	iface, _ := recv.Type().Underlying().(*types.Interface)
	var out []*types.Func
	for _, t := range f.named {
		if types.IsInterface(t) || t.TypeParams().Len() > 0 || !types.Implements(types.NewPointer(t), iface) {
			continue
		}
		if m, _, _ := types.LookupFieldOrMethod(types.NewPointer(t), true, fn.Pkg(), fn.Name()); m != nil {
			if m, ok := m.(*types.Func); ok {
				out = append(out, m.Origin())
			}
		}
	}
	f.impl[fn] = out
	return out
}

func constText(e ast.Expr, info *types.Info) (string, bool) {
	if v := info.Types[e].Value; v != nil && v.Kind() == constant.String {
		return constant.StringVal(v), true
	}
	return "", false
}

// place is where the text e is written: its constant, for a name.
func (f *flow) place(e ast.Expr, info *types.Info) string {
	at := e.Pos()
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		if o := info.Uses[e]; o != nil && o.Pkg() != nil {
			at = o.Pos()
		}
	case *ast.SelectorExpr:
		if o := info.Uses[e.Sel]; o != nil && f.packages[o.Pkg().Path()] != nil {
			at = o.Pos()
		}
	}
	return f.at(at)
}

func (f *flow) at(p token.Pos) string {
	pos := f.s.fset.Position(p)
	name, err := filepath.Rel(f.s.root, pos.Filename)
	if err != nil {
		name = pos.Filename
	}
	return fmt.Sprintf("%s:%d", filepath.ToSlash(name), pos.Line)
}

// queryOf is the text of the query whose row e scans.
func (f *flow) queryOf(e ast.Expr, info *types.Info, depth int) (sql, at string, ok bool) {
	if depth > 4 {
		return "", "", false
	}
	switch e := ast.Unparen(e).(type) {
	case *ast.SelectorExpr:
		return f.queryOf(e.X, info, depth+1)
	case *ast.CallExpr:
		for _, a := range e.Args {
			if sql, ok := constText(a, info); ok {
				return sql, f.place(a, info), true
			}
		}
	case *ast.Ident:
		for _, o := range f.origins[info.Uses[e]] {
			if o.expr != nil && o.result == 0 {
				return f.queryOf(o.expr, o.info, depth+1)
			}
		}
	}
	return "", "", false
}

// conversions are the calls that get a Parse function, or are one.
func (f *flow) conversions(file *ast.File, info *types.Info) (out []conversion) {
	parses := func(e ast.Expr) string {
		sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
		if !ok {
			return ""
		}
		fn, ok := info.Uses[sel.Sel].(*types.Func)
		if !ok || fn.Pkg() == nil || !strings.HasSuffix(fn.Pkg().Path(), "/"+generatedDir) {
			return ""
		}
		name := strings.TrimPrefix(fn.Name(), "Parse")
		if _, ok := f.enums[name]; !ok || name == fn.Name() {
			return ""
		}
		return name
	}
	ast.Inspect(file, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		enum, texts := parses(c.Fun), c.Args
		for i, a := range c.Args {
			if name := parses(a); name != "" {
				enum, texts = name, slices.Delete(slices.Clone(c.Args), i, i+1)
			}
		}
		if enum == "" {
			return true
		}
		got := conversion{at: f.at(c.Pos()), enum: enum}
		w := &walk{f: f, seen: map[any]bool{}}
		texts = slices.DeleteFunc(slices.Clone(texts), func(t ast.Expr) bool { return !isText(info.Types[t].Type) })
		if len(texts) == 0 {
			return true
		}
		for _, t := range texts {
			w.result(t, info, nil, 0)
		}
		got.open, got.columns = w.open, w.columns
		for _, r := range w.found {
			if r.word != "" && !slices.Contains(f.enums[enum], r.word) && !slices.ContainsFunc(got.unknown, func(u reach) bool { return u.word == r.word && u.at == r.at }) {
				got.unknown = append(got.unknown, r)
			}
		}
		out = append(out, got)
		return true
	})
	return out
}

// isText reports whether t is a text, or points to texts or holds them.
func isText(t types.Type) bool {
	switch t := under(t).(type) {
	case *types.Basic:
		return t.Info()&types.IsString != 0
	case *types.Pointer:
		return isText(t.Elem())
	case *types.Slice:
		return isText(t.Elem())
	}
	return false
}

// walk collects the words that can get to one place.
type walk struct {
	f       *flow
	seen    map[any]bool
	found   []reach
	open    []string // where it lost the trail
	columns []string
}

type step struct {
	o    any
	at   ast.Expr
	call *ast.CallExpr
}

func (w *walk) word(s, at, via string) {
	w.found = append(w.found, reach{s, at, via})
}

func (w *walk) lost(at ast.Expr) {
	if p := w.f.at(at.Pos()); !slices.Contains(w.open, p) {
		w.open = append(w.open, p)
	}
}

func (w *walk) origin(o origin, stack *call) {
	if o.expr == nil {
		w.query(o.query, o.sql)
		return
	}
	w.result(o.expr, o.info, stack, o.result)
}

func (w *walk) query(vs []datum, at string) {
	for _, v := range vs {
		switch {
		case v.col != column{}:
			n := len(w.found)
			w.column(v.col)
			w.found = append(w.found[:n], slices.DeleteFunc(slices.Clone(w.found[n:]), func(r reach) bool { return !v.can(r.word) })...)
		case v.open:
			if !slices.Contains(w.open, at) {
				w.open = append(w.open, at)
			}
		case v.param == 0:
			w.word(v.word, atLine(at, v.line), "")
		}
	}
}

func atLine(at string, line int) string {
	file, first, ok := strings.Cut(at, ":")
	if !ok {
		return fmt.Sprintf("%s:%d", at, line+1)
	}
	n := 0
	fmt.Sscan(first, &n)
	return fmt.Sprintf("%s:%d", file, n+line)
}

// column adds the words a column can hold: those its CHECK allows, or without one
// those the service is seen to write.
func (w *walk) column(c column) {
	f := w.f
	if words, ok := f.schema.allowed(c); ok {
		for _, s := range words {
			w.word(s, "a CHECK in the migrations", c.String())
		}
		return
	}
	if !slices.Contains(w.columns, c.String()) {
		w.columns = append(w.columns, c.String())
	}
	if f.doing[c] {
		return
	}
	if _, ok := f.columns[c]; !ok {
		f.doing[c] = true
		in := &walk{f: f, seen: map[any]bool{}}
		for _, o := range f.writes[c] {
			in.origin(o, nil)
		}
		delete(f.doing, c)
		f.columns[c], f.gaps[c] = in.found, in.open
	}
	for _, r := range f.columns[c] {
		if r.via == "" {
			r.via = c.String()
		}
		w.word(r.word, r.at, r.via)
	}
	for _, o := range f.gaps[c] {
		if !slices.Contains(w.open, o) {
			w.open = append(w.open, o)
		}
	}
}

// result follows the n-th value of e.
func (w *walk) result(e ast.Expr, info *types.Info, stack *call, n int) {
	e = ast.Unparen(e)
	if s, ok := constText(e, info); ok {
		w.word(s, w.f.place(e, info), "")
		return
	}
	switch t := under(info.Types[e].Type).(type) {
	case *types.Signature:
		return
	case *types.Basic:
		if t.Info()&types.IsString == 0 {
			return
		}
	}
	switch e := e.(type) {
	case *ast.Ident:
		w.object(info.Uses[e], e, stack)
	case *ast.SelectorExpr:
		if name := generated(info.Types[e].Type); name != "" && w.f.enums[name] != nil {
			w.enum(name, e, info)
			return
		}
		if f, ok := info.Uses[e.Sel].(*types.Var); ok && f.IsField() && w.f.packages[f.Pkg().Path()] == nil {
			// A text of a library's type, as pgtype.Text: this one, not each there is.
			w.result(e.X, info, stack, 0)
			return
		}
		w.object(info.Uses[e.Sel], e, stack)
	case *ast.StarExpr:
		w.result(e.X, info, stack, 0)
	case *ast.UnaryExpr:
		w.result(e.X, info, stack, 0)
	case *ast.SliceExpr:
		w.result(e.X, info, stack, 0)
	case *ast.TypeAssertExpr:
		w.result(e.X, info, stack, 0)
	case *ast.IndexExpr:
		w.result(e.X, info, stack, 0)
	case *ast.CompositeLit:
		for _, x := range e.Elts {
			if kv, ok := x.(*ast.KeyValueExpr); ok {
				if x = kv.Value; n == keys {
					x = kv.Key
				}
			}
			w.result(x, info, stack, 0)
		}
	case *ast.CallExpr:
		w.called(e, info, stack, n)
	default:
		if tv := info.Types[e]; !tv.IsNil() {
			w.lost(e)
		}
	}
}

// enum adds the words of an enum's value: the one its variable names, or all.
func (w *walk) enum(name string, e ast.Expr, info *types.Info) {
	if sel, ok := ast.Unparen(e).(*ast.SelectorExpr); ok {
		if v, ok := info.Uses[sel.Sel].(*types.Var); ok && !v.IsField() && v.Pkg() != nil && strings.HasSuffix(v.Pkg().Path(), "/"+generatedDir) {
			flat := func(s string) string {
				return strings.ToLower(strings.Map(func(r rune) rune {
					if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
						return r
					}
					return -1
				}, s))
			}
			for _, s := range w.f.enums[name] {
				if flat(name+s) == flat(v.Name()) {
					w.word(s, w.f.at(e.Pos()), "")
					return
				}
			}
		}
	}
	for _, s := range w.f.enums[name] {
		w.word(s, w.f.at(e.Pos()), "")
	}
}

func (w *walk) object(o types.Object, e ast.Expr, stack *call) {
	o = origOf(o)
	if _, isNil := o.(*types.Nil); isNil || o == nil {
		return
	}
	var top *ast.CallExpr
	if stack != nil {
		top = stack.expr
	}
	key := step{o: o, call: top}
	if w.seen[key] {
		return
	}
	w.seen[key] = true
	from := w.f.origins[o]
	if fn := w.f.owner[o]; fn != nil {
		i := slices.Index(w.f.funcs[fn].params, o)
		give := func(c call, rest *call) {
			args := c.expr.Args
			if body := w.f.funcs[fn]; body.variadic && i == len(body.params)-1 {
				for _, a := range args[min(i, len(args)):] {
					w.result(a, c.in, rest, 0)
				}
			} else if i < len(args) && (len(args) == len(body.params) || body.variadic) {
				w.result(args[i], c.in, rest, 0)
			} else if len(args) == 1 {
				w.result(args[0], c.in, rest, i)
			}
		}
		if stack != nil && slices.ContainsFunc(w.f.callers[fn], func(c call) bool { return c.expr == stack.expr }) {
			give(*stack, stack.next)
		} else {
			callers := w.f.callers[fn]
			for _, c := range callers {
				give(c, nil)
			}
			if len(callers) == 0 {
				w.lost(e)
			}
		}
	} else if len(from) == 0 {
		w.lost(e)
	}
	if v, ok := o.(*types.Var); ok && (v.IsField() || v.Pkg() != nil && v.Parent() == v.Pkg().Scope()) {
		stack = nil // written anywhere
	}
	for _, f := range from {
		w.origin(f, stack)
	}
}

// unchanged are the functions of the standard library that give back one of the texts
// they get.
var unchanged = []string{"strings.TrimSpace", "strings.Clone", "strings.TrimFunc", "cmp.Or", "slices.Clone", "slices.Concat", "slices.Compact", "slices.Sorted", "slices.Collect", "slices.Values", "maps.Clone", "maps.Values", "maps.Keys"}

func (w *walk) called(e *ast.CallExpr, info *types.Info, stack *call, n int) {
	if tv := info.Types[ast.Unparen(e.Fun)]; tv.IsType() {
		w.result(e.Args[0], info, stack, 0)
		return
	} else if tv.IsBuiltin() {
		for _, a := range e.Args {
			w.result(a, info, stack, 0)
		}
		return
	}
	fn := callee(e, info)
	if fn == nil {
		var to []any
		if _, isParam := w.f.owner[target(e.Fun, info)]; isParam && stack != nil {
			// The function the caller at hand gives, not those of all.
			o := origOf(target(e.Fun, info))
			if of := w.f.owner[o]; slices.ContainsFunc(w.f.callers[of], func(c call) bool { return c.expr == stack.expr }) {
				if i := slices.Index(w.f.funcs[of].params, o); i < len(stack.expr.Args) {
					to = w.f.functions(stack.expr.Args[i], stack.in, 0)
				}
			}
		}
		if to == nil {
			to = w.f.functions(e.Fun, info, 0)
		}
		w.into(to, e, info, stack, n)
		return
	}
	// An enum's own word.
	if sel, ok := ast.Unparen(e.Fun).(*ast.SelectorExpr); ok && fn.Name() == "String" {
		if name := generated(info.Types[sel.X].Type); name != "" && w.f.enums[name] != nil {
			w.enum(name, sel.X, info)
			return
		}
	}
	full := ""
	if fn.Pkg() != nil {
		full = fn.Pkg().Path() + "." + fn.Name()
	}
	switch {
	case slices.Contains(unchanged, full):
		if full == "maps.Keys" {
			n = keys
		}
		for _, a := range e.Args {
			w.result(a, info, stack, n)
		}
		return
	case full == "strings.ToUpper" || full == "strings.ToLower":
		to := map[string]func(string) string{"strings.ToUpper": strings.ToUpper, "strings.ToLower": strings.ToLower}[full]
		in := &walk{f: w.f, seen: maps.Clone(w.seen)}
		in.result(e.Args[0], info, stack, 0)
		for _, r := range in.found {
			w.word(to(r.word), r.at, r.via)
		}
		w.open, w.columns = append(w.open, in.open...), append(w.columns, in.columns...)
		return
	}
	var to []any
	for _, b := range w.f.bodies(fn) {
		to = append(to, b)
	}
	w.into(to, e, info, stack, n)
}

// into follows the n-th value of the call e, which runs one of to.
func (w *walk) into(functions []any, e *ast.CallExpr, info *types.Info, stack *call, n int) {
	known := false
	for _, to := range functions {
		body := w.f.funcs[to]
		if body == nil {
			continue
		}
		known = true
		depth := 0
		for c := stack; c != nil; c = c.next {
			depth++
		}
		next := &call{expr: e, in: info, next: stack}
		if depth > 8 {
			next = nil
		}
		key := step{o: to, call: e, at: e}
		if w.seen[key] && depth > 3 {
			continue
		}
		w.seen[key] = true
		for _, r := range body.returns {
			switch {
			case len(r) == 0 && n < len(body.results) && n >= 0:
				w.object(body.results[n], e, next)
			case len(r) == 1 && n > 0:
				w.result(r[0], body.info, next, n)
			case n < len(r) && n >= 0:
				w.result(r[n], body.info, next, 0)
			}
		}
	}
	if !known {
		w.lost(e)
	}
}

// String says how far the words of c were followed.
func (c conversion) String() string {
	how := "every word is known"
	switch {
	case len(c.open) > 0:
		how = "not followed at " + strings.Join(c.open, ", ")
	case len(c.columns) > 0:
		how = "every word written today is known"
	}
	if len(c.columns) > 0 {
		how += "; no CHECK bounds " + strings.Join(c.columns, ", ")
	}
	return c.at + " " + c.enum + ": " + how
}

// checkWords refuses each word that can get to an enum that lacks it, but for
// those excepted. Of the rest it says how much it could follow.
func checkWords(code *source, excepted []wordException, out io.Writer) error {
	all, err := code.words()
	if err != nil {
		return err
	}
	var found []error
	refuse := func(msg string, args ...any) { found = append(found, fmt.Errorf("openapigen: "+msg, args...)) }
	open, unbound := 0, 0
	for _, c := range all {
		if len(c.open) > 0 {
			open++
		} else if len(c.columns) > 0 {
			unbound++
		}
		for _, r := range c.unknown {
			i := slices.IndexFunc(excepted, func(e wordException) bool { return e.Enum == c.enum && e.Word == r.word })
			if i >= 0 {
				excepted[i].used = true
				continue
			}
			in := ""
			if r.via != "" {
				in = " into " + r.via
			}
			refuse("%s answers %q as %s, which lacks it; %s writes it%s. Add it to %s, or name it in %s with the reason it never gets there", c.at, r.word, c.enum, r.at, in, document, exceptionsFile)
		}
	}
	for _, e := range excepted {
		if !e.used {
			refuse("%s excepts the word %s of %s, which nothing writes; remove it", exceptionsFile, e.Word, e.Enum)
		}
	}
	if len(all) > 0 {
		fmt.Fprintf(out, "openapigen: texts that become an enum: %d, %d followed to the end, %d of them from a column no CHECK bounds; %d not. \"openapigen words\" lists them\n", len(all), len(all)-open, unbound, open)
	}
	return errors.Join(found...)
}

// listWords lists every text that becomes an enum, and what is known of it.
func listWords(root string, out io.Writer) error {
	code, err := load(root, "./...")
	if err != nil {
		return err
	}
	all, err := code.words()
	if err != nil {
		return err
	}
	for _, c := range all {
		fmt.Fprintln(out, c)
		for _, r := range c.unknown {
			fmt.Fprintf(out, "\tlacks %q, which %s writes\n", r.word, r.at)
		}
	}
	return nil
}
