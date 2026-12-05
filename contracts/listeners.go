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
}

// ScanListeners reads the repository's non-test Go code and returns every
// eventstream.Listener literal it declares, written out (eventstream.Listener{…})
// or as an element of a []eventstream.Listener{…}. Its ConsumerID must be a
// string literal or a string constant of the same package, so the guard can
// match it to the pact's rows, as the Java guard matches listener classes.
func ScanListeners(root string) ([]ListenerSite, error) {
	type pending struct {
		dir, ident string
		site       ListenerSite
	}
	var found []pending
	consts := map[string]map[string]string{} // package dir → const name → value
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
				if key, ok := kv.Key.(*ast.Ident); !ok || key.Name != "ConsumerID" {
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
