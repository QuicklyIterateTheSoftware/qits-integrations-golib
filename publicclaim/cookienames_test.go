package publicclaim

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
)

// TestPlatformCookiesAreAuthsNames ties platformCookies to the names the
// auth package defines, which this package may not import.
func TestPlatformCookiesAreAuthsNames(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "../auth/session.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	ast.Inspect(f, func(n ast.Node) bool {
		if v, ok := n.(*ast.ValueSpec); ok && len(v.Values) == len(v.Names) {
			for i, id := range v.Names {
				if lit, ok := v.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					names[id.Name], _ = strconv.Unquote(lit.Value)
				}
			}
		}
		return true
	})
	want := []string{names["DefaultSessionCookie"], names["DeviceCookie"], names["HostDeviceCookie"]}
	if want[0] == "" || want[1] == "" || want[2] == "" {
		t.Fatalf("auth/session.go no longer defines the three cookie names: %v", want)
	}
	if len(platformCookies) != 3 || platformCookies[0] != want[0] || platformCookies[1] != want[1] ||
		platformCookies[2] != want[2] {
		t.Fatalf("platformCookies %v, auth defines %v", platformCookies, want)
	}
}
