package contracts

import (
	"fmt"
	"go/ast"
	"go/token"
	"strconv"
)

// eventstreamImport is the end of qits-eventstream-golib's import path.
const eventstreamImport = "qits-eventstream-golib"

// ListenerSite is a durable listener the code declares: an
// eventstream.Listener composite literal.
type ListenerSite struct {
	// ConsumerID is the listener's ConsumerID; "" when Guard cannot read it.
	ConsumerID string
	// Where is the literal's position.
	Where string
	// Problem says why ConsumerID could not be read; "" when it was.
	Problem string
	// Names are the event names the literal's Names field holds, as written,
	// when NamesKnown.
	Names []string
	// NamesKnown says whether Names could be read: Names is a []string{…} of
	// string literals and string constants of the package, or names a
	// package-level variable of the package that is one. Anything else (a
	// call, another package's variable, an append) leaves it false, which is
	// no error in itself: Guard then takes the names the test passes, and fails
	// when it passes none.
	NamesKnown bool
}

// namesExpr is the Names field of a listener literal as written: the elements
// of a []string{…} (each a string literal or an identifier), or the identifier
// of a package-level variable.
type namesExpr struct {
	elements []ast.Expr
	variable string
	readable bool
}

// ScanListeners reads the repository's non-test Go code and returns every
// eventstream.Listener literal it declares, written out (eventstream.Listener{…})
// or as an element of a []eventstream.Listener{…}. Its ConsumerID must be a
// string literal or a string constant of the same package, so the guard can
// match it to the pact's rows, as the Java guard matches listener classes.
// Its Names are read when they can be (ListenerSite.NamesKnown); a literal
// without a Names field leaves them unknown, since they may be set elsewhere.
func ScanListeners(root string) ([]ListenerSite, error) {
	type pending struct {
		dir, ident string
		names      namesExpr
		site       ListenerSite
	}
	var found []pending
	consts := map[string]map[string]string{}          // package dir → const name → value
	vars := map[string]map[string]*ast.CompositeLit{} // package dir → var name → its []string{…}
	err := walkGoFiles(root, func(f *ast.File, dir string, fset *token.FileSet) {
		local := ""
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			if path == "testing" {
				return // test support, which no binary links
			}
			if importEndsWith(path, eventstreamImport) {
				local = "eventstream"
				if imp.Name != nil {
					local = imp.Name.Name
				}
			}
		}
		collectConsts(f, consts, dir)
		collectNameLists(f, vars, dir)
		if local == "" {
			return
		}
		isListener := func(e ast.Expr) bool {
			sel, ok := e.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Listener" {
				return false
			}
			pkg, ok := sel.X.(*ast.Ident)
			return ok && pkg.Name == local
		}
		take := func(lit *ast.CompositeLit) {
			p := pending{dir: dir, site: ListenerSite{Where: fset.Position(lit.Pos()).String()}}
			p.site.Problem = "its ConsumerID is not set"
			for _, el := range lit.Elts {
				kv, ok := el.(*ast.KeyValueExpr)
				if !ok {
					p.site.Problem = "it is written without field names; name ConsumerID"
					break
				}
				key, ok := kv.Key.(*ast.Ident)
				if ok && key.Name == "Names" {
					p.names = readNamesExpr(kv.Value)
					continue
				}
				if !ok || key.Name != "ConsumerID" {
					continue
				}
				switch v := kv.Value.(type) {
				case *ast.BasicLit:
					if id, err := strconv.Unquote(v.Value); v.Kind == token.STRING && err == nil {
						p.site.ConsumerID, p.site.Problem = id, ""
					}
				case *ast.Ident:
					p.ident, p.site.Problem = v.Name, ""
				default:
					p.site.Problem = "its ConsumerID is neither a string literal nor a constant of its package"
				}
			}
			found = append(found, p)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if isListener(lit.Type) {
				take(lit)
				return true
			}
			var elt ast.Expr
			switch t := lit.Type.(type) {
			case *ast.ArrayType:
				elt = t.Elt
			case *ast.MapType:
				elt = t.Value
			}
			if elt != nil && isListener(elt) {
				for _, el := range lit.Elts {
					if kv, ok := el.(*ast.KeyValueExpr); ok {
						el = kv.Value
					}
					if inner, ok := el.(*ast.CompositeLit); ok && inner.Type == nil {
						take(inner)
					}
				}
			}
			return true
		})
	})
	if err != nil {
		return nil, err
	}
	sites := make([]ListenerSite, 0, len(found))
	for _, p := range found {
		if p.ident != "" {
			if v, ok := consts[p.dir][p.ident]; ok {
				p.site.ConsumerID = v
			} else {
				p.site.Problem = fmt.Sprintf("its ConsumerID %s is not a string constant of its package", p.ident)
			}
		}
		p.site.Names, p.site.NamesKnown = resolveNames(p.names, consts[p.dir], vars[p.dir])
		sites = append(sites, p.site)
	}
	return sites, nil
}

// collectConsts records the package-level string constants of f.
func collectConsts(f *ast.File, consts map[string]map[string]string, dir string) {
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) != len(vs.Values) {
				continue
			}
			for i, name := range vs.Names {
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				if v, err := strconv.Unquote(lit.Value); err == nil {
					if consts[dir] == nil {
						consts[dir] = map[string]string{}
					}
					consts[dir][name.Name] = v
				}
			}
		}
	}
}

// isStringList tells whether lit is written []string{…}.
func isStringList(lit *ast.CompositeLit) bool {
	at, ok := lit.Type.(*ast.ArrayType)
	if !ok || at.Len != nil {
		return false
	}
	elt, ok := at.Elt.(*ast.Ident)
	return ok && elt.Name == "string"
}

// readNamesExpr is a Names field's value as the guard can read it.
func readNamesExpr(e ast.Expr) namesExpr {
	switch v := e.(type) {
	case *ast.CompositeLit:
		if isStringList(v) {
			return namesExpr{elements: v.Elts, readable: true}
		}
	case *ast.Ident:
		return namesExpr{variable: v.Name, readable: true}
	}
	return namesExpr{}
}

// resolveNames reads the names: each element a string literal or a string
// constant of the package, a variable one of the package's []string{…}.
func resolveNames(n namesExpr, consts map[string]string, vars map[string]*ast.CompositeLit) ([]string, bool) {
	if !n.readable {
		return nil, false
	}
	elements := n.elements
	if n.variable != "" {
		lit, ok := vars[n.variable]
		if !ok {
			return nil, false
		}
		elements = lit.Elts
	}
	names := []string{}
	for _, el := range elements {
		switch v := el.(type) {
		case *ast.BasicLit:
			s, err := strconv.Unquote(v.Value)
			if v.Kind != token.STRING || err != nil {
				return nil, false
			}
			names = append(names, s)
		case *ast.Ident:
			s, ok := consts[v.Name]
			if !ok {
				return nil, false
			}
			names = append(names, s)
		default:
			return nil, false
		}
	}
	return names, true
}

// collectNameLists records the package-level variables of f whose value is a
// []string{…} literal.
func collectNameLists(f *ast.File, vars map[string]map[string]*ast.CompositeLit, dir string) {
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) != len(vs.Values) {
				continue
			}
			for i, name := range vs.Names {
				lit, ok := vs.Values[i].(*ast.CompositeLit)
				if !ok || !isStringList(lit) {
					continue
				}
				if vars[dir] == nil {
					vars[dir] = map[string]*ast.CompositeLit{}
				}
				vars[dir][name.Name] = lit
			}
		}
	}
}
