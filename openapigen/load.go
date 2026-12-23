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

// typecheck reads files as the package path.
func (s *source) typecheck(path string, files []*ast.File) (*types.Info, *types.Package, error) {
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}, Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: s.importer, FakeImportC: true}
	pkg, err := conf.Check(path, s.fset, files, info)
	return info, pkg, err
}

// registration is a place where code hands a route to a mux.
type registration struct {
	at, file string
	pattern  string // "" when it is no constant
}

// routes are the registrations in the code the repository's programs are made
// of, the generated code aside, and which of the generated functions named
// registers it uses. A package no program imports (a test kit) serves nothing.
func (s *source) routes(registers []string) (found []registration, used map[string]bool, err error) {
	used = map[string]bool{}
	reached := map[string]bool{}
	for path, p := range s.packages {
		if p.Name == "main" && s.own(p) {
			reached[path] = true
			for _, d := range p.Deps {
				reached[d] = true
			}
		}
	}
	for path, p := range s.packages {
		if !reached[path] || !s.own(p) || p.Dir == filepath.Join(s.root, generatedDir) {
			continue
		}
		var files []*ast.File
		for _, name := range slices.Concat(p.GoFiles, p.CgoFiles) {
			f, err := parser.ParseFile(s.fset, filepath.Join(p.Dir, name), nil, parser.SkipObjectResolution)
			if err != nil {
				return nil, nil, fmt.Errorf("openapigen: %w", err)
			}
			files = append(files, f)
		}
		// Without its types a registration would go unseen.
		info, _, err := s.typecheck(path, files)
		if err != nil {
			return nil, nil, fmt.Errorf("openapigen: %s does not build: %w", path, err)
		}
		for _, f := range files {
			found = append(found, s.registrations(f, info)...)
		}
		for _, obj := range info.Uses {
			if fn, ok := obj.(*types.Func); ok && fn.Pkg() != nil && slices.Contains(registers, fn.Name()) &&
				strings.HasSuffix(fn.Pkg().Path(), "/"+generatedDir) {
				used[fn.Name()] = true
			}
		}
	}
	slices.SortFunc(found, func(a, b registration) int { return strings.Compare(a.at, b.at) })
	return found, used, nil
}

// registrations finds them by their type, func(pattern string, handler), be
// it a method of a mux, a function or a variable, and be it called or handed
// on. A function of that type may pass its own pattern on: its callers are
// found instead.
func (s *source) registrations(file *ast.File, info *types.Info) []registration {
	var out []registration
	add := func(at ast.Node, pattern ast.Expr) {
		pos := s.fset.Position(at.Pos())
		name, err := filepath.Rel(s.root, pos.Filename)
		if err != nil {
			name = pos.Filename
		}
		r := registration{at: fmt.Sprintf("%s:%d", name, pos.Line), file: filepath.ToSlash(name)}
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
