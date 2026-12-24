package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// source is a repository's Go code. It is read with go list and go/types, as
// golang.org/x/tools would have to stand in every service's go.sum.
type source struct {
	root     string
	fset     *token.FileSet
	packages map[string]*listed
	importer types.Importer
	order    []string // the packages, each after what it imports
}

type listed struct {
	ImportPath, Name, Dir, Export string
	GoFiles, CgoFiles, Deps       []string
	ImportMap                     map[string]string
	Module                        *struct{ Dir string }
	Error                         *struct{ Pos, Err string }
}

// own reports whether p is of the repository itself. A workspace (go.work) has
// more than one main module.
func (s *source) own(p *listed) bool { return p.Module != nil && p.Module.Dir == s.root }

// load lists the packages patterns name in root, and what they import.
func load(root string, patterns ...string) (*source, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	// Symbolic links resolved, as go list names its folders.
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return nil, err
	}
	cmd := exec.Command("go", append([]string{"list", "-e", "-export", "-deps", "-json=ImportPath,Name,Dir,Export,GoFiles,CgoFiles,Deps,ImportMap,Module,Error", "--"}, patterns...)...)
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("openapigen: go list: %w: %s", err, stderr.String())
	}
	s := &source{root: root, fset: token.NewFileSet(), packages: map[string]*listed{}}
	dec := json.NewDecoder(bytes.NewReader(out))
	var broken []error
	own := 0
	for {
		var p listed
		if err := dec.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("openapigen: go list: %w", err)
		}
		// go list -e names what it cannot load or compile, be it the pattern,
		// a package that is not there or one with an error in it.
		if p.Error != nil {
			at := p.ImportPath
			if p.Error.Pos != "" {
				at = p.Error.Pos
			}
			broken = append(broken, fmt.Errorf("openapigen: %s: %s", at, strings.TrimSpace(p.Error.Err)))
		}
		if s.own(&p) {
			own++
		}
		s.packages[p.ImportPath] = &p
		s.order = append(s.order, p.ImportPath)
	}
	if len(broken) > 0 {
		return nil, errors.Join(broken...)
	}
	if own == 0 && len(s.packages) > 0 && patterns[0] == "./..." {
		return nil, fmt.Errorf("openapigen: go list shows no package of %s", root)
	}
	s.importer = importer.ForCompiler(s.fset, "gc", func(path string) (io.ReadCloser, error) {
		if p := s.packages[path]; p != nil && p.Export != "" {
			return os.Open(p.Export)
		}
		return nil, fmt.Errorf("%s is not compiled", path)
	})
	return s, nil
}

func newInfo() *types.Info {
	return &types.Info{Uses: map[*ast.Ident]types.Object{}, Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}}
}

// typecheck reads files as the package path.
func (s *source) typecheck(path string, files []*ast.File) (*types.Info, *types.Package, error) {
	info := newInfo()
	conf := types.Config{Importer: s.importer, FakeImportC: true}
	pkg, err := conf.Check(path, s.fset, files, info)
	return info, pkg, err
}

// registration is a place where code hands a route to a mux.
type registration struct {
	at, file string
	pattern  string // "" when it is no constant
}

// literal is a value of a generated struct that is made without some of the
// fields the document requires; whole when it names no field at all.
type literal struct {
	at, name string
	missing  []string
	whole    bool
}

// sight is what the code the repository's programs are made of does.
type sight struct {
	routes []registration
	used   map[string]bool // which of the generated Register functions it uses
	// literals are the generated structs it makes and leaves fields out of.
	literals []literal
}

// reached are the packages the repository's programs are made of.
func (s *source) reached() map[string]bool {
	reached := map[string]bool{}
	for path, p := range s.packages {
		if p.Name == "main" && s.own(p) {
			reached[path] = true
			for _, d := range p.Deps {
				reached[d] = true
			}
		}
	}
	return reached
}

// look reads the code the repository's programs are made of, the generated
// code aside. A package no program imports (a test kit) serves nothing.
// registers are the generated Register functions, and required the fields the
// document requires of each generated struct.
func (s *source) look(registers []string, required map[string][]string) (*sight, error) {
	seen := &sight{used: map[string]bool{}}
	reached := s.reached()
	for path, p := range s.packages {
		if !reached[path] || !s.own(p) || p.Dir == filepath.Join(s.root, generatedDir) {
			continue
		}
		var files []*ast.File
		for _, name := range slices.Concat(p.GoFiles, p.CgoFiles) {
			f, err := parser.ParseFile(s.fset, filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
			if err != nil {
				return nil, fmt.Errorf("openapigen: %w", err)
			}
			files = append(files, f)
		}
		// Without its types a registration would go unseen.
		info, _, err := s.typecheck(path, files)
		if err != nil {
			return nil, fmt.Errorf("openapigen: %s does not build: %w", path, err)
		}
		for _, f := range files {
			seen.routes = append(seen.routes, s.registrations(f, info)...)
			seen.literals = append(seen.literals, s.literals(f, info, required)...)
		}
		for _, obj := range info.Uses {
			if fn, ok := obj.(*types.Func); ok && fn.Pkg() != nil && slices.Contains(registers, fn.Name()) &&
				strings.HasSuffix(fn.Pkg().Path(), "/"+generatedDir) {
				seen.used[fn.Name()] = true
			}
		}
	}
	slices.SortFunc(seen.routes, func(a, b registration) int { return strings.Compare(a.at, b.at) })
	slices.SortFunc(seen.literals, func(a, b literal) int { return strings.Compare(a.at, b.at) })
	return seen, nil
}

// at is the place of n, its file from the root.
func (s *source) at(n ast.Node) (place, file string) {
	pos := s.fset.Position(n.Pos())
	name, err := filepath.Rel(s.root, pos.Filename)
	if err != nil {
		name = pos.Filename
	}
	name = filepath.ToSlash(name)
	return fmt.Sprintf("%s:%d", name, pos.Line), name
}

// literals finds the composite literals of generated structs that leave out a
// required field: a field added to the document would go out as null or empty
// and nothing else would say so. The compiler holds one without keys to every
// field. An empty one returned beside an error is no answer.
func (s *source) literals(file *ast.File, info *types.Info, required map[string][]string) (out []literal) {
	unanswered := map[ast.Expr]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if ret, ok := n.(*ast.ReturnStmt); ok && fails(ret, info) {
			for _, r := range ret.Results {
				unanswered[inner(r)] = true
			}
		}
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		name := generated(info.Types[lit].Type)
		if name == "" || len(required[name]) == 0 {
			return true
		}
		named := map[string]bool{}
		for _, e := range lit.Elts {
			kv, ok := e.(*ast.KeyValueExpr)
			if !ok {
				return true
			}
			if id, ok := kv.Key.(*ast.Ident); ok {
				named[id.Name] = true
			}
		}
		l := literal{name: name, whole: len(lit.Elts) == 0}
		for _, field := range required[name] {
			if !named[field] {
				l.missing = append(l.missing, field)
			}
		}
		if len(l.missing) > 0 && !(l.whole && unanswered[lit]) {
			l.at, _ = s.at(lit)
			out = append(out, l)
		}
		return true
	})
	return out
}

// fails reports whether one of ret's results is an error, and not nil.
func fails(ret *ast.ReturnStmt, info *types.Info) bool {
	return slices.ContainsFunc(ret.Results, func(r ast.Expr) bool {
		tv := info.Types[r]
		return tv.Type != nil && !tv.IsNil() && types.Implements(tv.Type, errorType)
	})
}

var errorType = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

// inner is e without parentheses and &.
func inner(e ast.Expr) ast.Expr {
	e = ast.Unparen(e)
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op == token.AND {
		return ast.Unparen(u.X)
	}
	return e
}

// generated is the name of the generated type t is, or points to; "" when it
// is another.
func generated(t types.Type) string {
	if t == nil {
		return ""
	}
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := types.Unalias(t).(*types.Named)
	if !ok || n.Obj().Pkg() == nil || !strings.HasSuffix(n.Obj().Pkg().Path(), "/"+generatedDir) {
		return ""
	}
	return n.Obj().Name()
}

// registrations finds them by their type, func(pattern string, handler), be
// it a method of a mux, a function or a variable, and be it called or handed
// on. A function of that type may pass its own pattern on: its callers are
// found instead.
func (s *source) registrations(file *ast.File, info *types.Info) []registration {
	var out []registration
	add := func(at ast.Node, pattern ast.Expr) {
		place, file := s.at(at)
		r := registration{at: place, file: file}
		if pattern != nil {
			if v := info.Types[pattern].Value; v != nil && v.Kind() == constant.String {
				r.pattern = constant.StringVal(v)
			}
		}
		out = append(out, r)
	}
	called := map[ast.Expr]bool{}
	var walk func(n ast.Node, own []types.Object)
	walk = func(root ast.Node, own []types.Object) {
		ast.Inspect(root, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				if n.Body != nil && n != root {
					walk(n.Body, patternOf(n.Type, info))
					return false
				}
			case *ast.FuncLit:
				walk(n.Body, slices.Concat(own, patternOf(n.Type, info)))
				return false
			case *ast.CallExpr:
				fun := ast.Unparen(n.Fun)
				called[fun] = true
				if sel, ok := fun.(*ast.SelectorExpr); ok {
					called[sel.Sel] = true
				}
				if tv := info.Types[fun]; !tv.IsType() && registers(tv.Type) && len(n.Args) == 2 {
					id, ok := ast.Unparen(n.Args[0]).(*ast.Ident)
					if !ok || !slices.Contains(own, info.Uses[id]) {
						add(n, n.Args[0])
					}
				}
			case *ast.Ident:
				// Not called: mux.Handle or http.HandleFunc as a value.
				if fn, ok := info.Uses[n].(*types.Func); ok && !called[n] && registers(fn.Type()) {
					add(n, nil)
				}
			}
			return true
		})
	}
	walk(file, nil)
	return out
}

// patternOf is the pattern parameter of a function that registers, itself.
func patternOf(fn *ast.FuncType, info *types.Info) []types.Object {
	var names []*ast.Ident
	for _, f := range fn.Params.List {
		names = append(names, f.Names...)
	}
	if len(names) != 2 || !registers(info.Types[fn].Type) && !registers(signature(names, fn, info)) {
		return nil
	}
	return []types.Object{info.Defs[names[0]]}
}

func signature(names []*ast.Ident, fn *ast.FuncType, info *types.Info) types.Type {
	var params []*types.Var
	for _, n := range names {
		v, ok := info.Defs[n].(*types.Var)
		if !ok {
			return nil
		}
		params = append(params, v)
	}
	if fn.Results != nil && len(fn.Results.List) > 0 {
		return nil
	}
	return types.NewSignatureType(nil, nil, nil, types.NewTuple(params...), nil, false)
}

// registers reports whether t is func(string, handler), the handler an
// http.Handler, an http.HandlerFunc or a function that serves.
func registers(t types.Type) bool {
	if t == nil {
		return false
	}
	sig, ok := t.Underlying().(*types.Signature)
	if !ok || sig.Params().Len() != 2 || sig.Results().Len() != 0 {
		return false
	}
	first, ok := sig.Params().At(0).Type().Underlying().(*types.Basic)
	return ok && first.Info()&types.IsString != 0 && serves(sig.Params().At(1).Type())
}

func serves(t types.Type) bool {
	if m, _, _ := types.LookupFieldOrMethod(t, true, nil, "ServeHTTP"); m != nil {
		_, ok := m.(*types.Func)
		return ok
	}
	sig, ok := t.Underlying().(*types.Signature)
	return ok && sig.Params().Len() == 2 && sig.Results().Len() == 0 &&
		types.TypeString(sig.Params().At(0).Type(), nil) == "net/http.ResponseWriter" &&
		types.TypeString(sig.Params().At(1).Type(), nil) == "*net/http.Request"
}
