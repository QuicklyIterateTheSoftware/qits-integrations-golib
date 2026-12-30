package contracts

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// GuardOptions say what Guard holds the code to.
type GuardOptions struct {
	// Pacts are every consumer pact this repository runs: its own and the
	// kits' (IdpPact, EventsPact).
	Pacts []ConsumerPact
	// Excluded names call sites and library uses that need no pact, each with
	// its reason: "<package dir>.<Func>" for a call site, the library use's
	// name (see Library) for a library. A blank reason is refused.
	// "listener:<ConsumerID>" lets every event of a durable listener pass
	// without a message pact, "listener:<ConsumerID>/<Event>" one of them
	// (ExcludedListenerPrefix); it must name a listener the code declares and an
	// event it subscribes to, and is not in the excluded-calls report.
	Excluded map[string]string
	// Report, when set, is the repository-relative path of the committed
	// excluded-calls report (conventionally ExcludedCallsFile,
	// "docs/excluded-calls.json"): every exclusion and every used exempt
	// library, where the code makes it and how often (see ExcludedReport).
	// Guard compares it with the code, or rewrites it under
	// QITS_GOLDEN_UPDATE=true, and writes a copy to ExcludedCallsReportCopy.
	// Empty, no report is built.
	Report string
}

// Library is an entry point of a platform Go library that makes calls to a
// qits service on the caller's behalf. Guard finds its use in the code by the
// import path's last elements and the name, so the domain is never written.
type Library struct {
	// Name is how Guard and GuardOptions.Excluded name the use: "auth.FromEnv".
	Name string
	// Import is the end of the import path: "qits-integrations-golib/auth".
	Import string
	// Idents are the package-level functions or types whose use makes the calls.
	Idents []string
	// Provider is the provider repository the calls go to, "" when it is no
	// qits REST API (Guard then wants an exclusion).
	Provider string
	// Operations are the provider's operations the pact must hold.
	Operations []string
	// Exempt is why the use needs no pact at all; "" when it needs one.
	Exempt string
}

// Libraries are the library entry points Guard knows. A library that gains a
// call adds its entry here with its kit.
var Libraries = []Library{
	{Name: "auth.ClientCredentials", Import: "qits-integrations-golib/auth", Idents: []string{"FromEnv", "ClientCredentials"},
		Provider: "qits-idp-service", Operations: []string{"issueToken"}},
	{Name: "auth.Validator", Import: "qits-integrations-golib/auth", Idents: []string{"NewValidator", "Validator"},
		Provider: "qits-idp-service", Operations: []string{"getOpenIdConfiguration", "getJwks"}},
	// The ingress parts (qits-3260): IdpPact with IdpCalls.Grant,
	// IntrospectToken and IntrospectSession.
	{Name: "auth.Normalizer", Import: "qits-integrations-golib/auth", Idents: []string{"Normalizer"},
		Provider: "qits-idp-service", Operations: []string{"issueToken", "introspectToken"}},
	{Name: "auth.DockerRealm", Import: "qits-integrations-golib/auth", Idents: []string{"DockerRealm"},
		Provider: "qits-idp-service", Operations: []string{"issueToken", "introspectToken"}},
	{Name: "auth.SessionGate", Import: "qits-integrations-golib/auth", Idents: []string{"SessionGate"},
		Provider: "qits-idp-service", Operations: []string{"introspectSession"}},
	{Name: "eventstream.New", Import: "qits-eventstream-golib", Idents: []string{"New"},
		Provider: "qits-events-service", Operations: []string{"publishEvent"}},
	// A durable listener's catch-up reads qits-events: EventsPact with EventsCalls.Listeners.
	{Name: "eventstream.Listener", Import: "qits-eventstream-golib", Idents: []string{"Listener"},
		Provider: "qits-events-service", Operations: []string{"listEvents"}},
	{Name: "trust.IssueWorkload", Import: "qits-integrations-golib/trust", Idents: []string{"IssueWorkload", "Workload"},
		Provider: "qits-certificates-service", Operations: []string{"issueWorkloadCertificate"}},
	{Name: "trust.NewAnchors", Import: "qits-integrations-golib/trust", Idents: []string{"NewAnchors", "Anchors"},
		Provider: "qits-certificates-service"},
	{Name: "tlscert.New", Import: "qits-integrations-golib/tlscert", Idents: []string{"New", "Holder"},
		Provider: "qits-certificates-service", Operations: []string{"getPublicCertificate"}},
	{Name: "toggles.New", Import: "qits-integrations-golib/toggles", Idents: []string{"New", "Client"},
		Provider: "qits-toggles-service", Operations: []string{"getToggleBoolean"}},
	// The stream may be any service's, so the use wants an exclusion that says which (qits-5566).
	{Name: "live.Listen", Import: "qits-integrations-golib/live", Idents: []string{"Listen"}},
	{Name: "telemetry.Setup", Import: "qits-integrations-golib/telemetry", Idents: []string{"Setup"},
		Exempt: "the OTLP export to qits-observability is an exporter's protocol, not a REST API; the Java services exclude it too"},
}

// httpCalls are the net/http functions that start an outbound request.
var httpCalls = map[string]bool{
	"NewRequest": true, "NewRequestWithContext": true, "Get": true, "Post": true, "Head": true, "PostForm": true,
}

// Guard fails the test when an outbound call has no pact, as the Java
// services' call-guard tests and the JS lint rule do. It reads every non-test
// Go file of the repository (not testdata, vendor or nested modules, and not a
// file that imports "testing": test support no binary links):
//
//   - a function that builds a request with net/http (NewRequest,
//     NewRequestWithContext, Get, Post, Head, PostForm) is a call site, named
//     "<package dir>.<Func>" or "<package dir>.<Type>.<Method>"; some row's
//     Client must name it, and every row's Client must name a call site;
//   - a use of a Library entry point needs a pact with its Provider holding
//     its Operations;
//   - every eventstream.Listener literal in the code needs its ConsumerID in
//     some pact's Listeners (EventsPact with EventsCalls.Listeners), and every
//     listener a pact names must be in the code, as the Java guard holds the
//     listener classes to the pact;
//   - a listener whose Names the guard can read (ListenerSite.NamesKnown) must
//     subscribe to the names its pact passes (ConsumerPact.ListenerNames);
//   - every name a durable listener subscribes to needs a Message in some pact
//     bound to it (GoldenMasters.EventPact with GoldenEvent.Listener). The
//     names are the pact's, else the code's; a listener for which neither
//     tells them fails, and so does one of every event ("*"), whose message
//     pacts cannot be listed;
//   - every pact's provider must be declared under contracts.pacts in
//     .config/qits/release.yml, or the release would not publish it.
//
// GuardOptions.Excluded exempts a call site, a library use, a durable listener
// or one event of it, with a reason.
//
// It also writes every durable listener, its names and those no message pact is
// bound to to ListenerPactsFile (see ListenerReport).
func Guard(t *testing.T, opts GuardOptions) {
	t.Helper()
	root := RepositoryRoot(".")
	for name, reason := range opts.Excluded {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("contracts: the exclusion of %s has no reason", name)
		}
	}
	sites, uses, positions, err := scanCalls(root)
	var listeners []ListenerSite
	if err == nil {
		listeners, err = ScanListeners(root)
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range sharedFiles(opts.Pacts) {
		t.Errorf("contracts: two pacts write %s, and each run would overwrite the other; join them with contracts.Merge", f)
	}
	bound := map[string]bool{}
	ops := map[string]map[string]bool{}
	for _, p := range opts.Pacts {
		if ops[p.Provider] == nil {
			ops[p.Provider] = map[string]bool{}
		}
		for _, r := range p.Rows {
			ops[p.Provider][r.OperationID] = true
			if r.Client != "" {
				bound[r.Client] = true
			}
		}
	}
	for _, site := range sortedKeys(sites) {
		if !bound[site] && opts.Excluded[site] == "" {
			t.Errorf("contracts: %s makes an outbound call (%s) and no pact row names it as its Client; add a row, or exclude it with a reason", site, sites[site])
		}
	}
	for _, client := range sortedKeys(bound) {
		if _, ok := sites[client]; !ok {
			t.Errorf("contracts: a pact row names the call site %s, which the code does not have", client)
		}
	}
	for _, lib := range Libraries {
		where, used := uses[lib.Name]
		if !used || lib.Exempt != "" || opts.Excluded[lib.Name] != "" {
			continue
		}
		if lib.Provider == "" || len(lib.Operations) == 0 {
			t.Errorf("contracts: %s uses %s, which has no pact kit yet; exclude it with a reason or add its kit", where, lib.Name)
			continue
		}
		for _, op := range lib.Operations {
			if !ops[lib.Provider][op] {
				t.Errorf("contracts: %s uses %s, which calls %s %s, and no pact holds that operation", where, lib.Name, lib.Provider, op)
			}
		}
	}
	guardListeners(t, listeners, opts.Pacts)
	checkListenerNames(t, listeners, opts.Pacts)
	d, err := ReadDeclaration(root)
	if err != nil {
		t.Fatal(err)
	}
	checkListenerPacts(t, root, d.Repository, listeners, opts)
	declared := map[string]bool{}
	for _, p := range d.Pacts {
		declared[p] = true
	}
	for provider := range ops {
		if !declared[provider] {
			t.Errorf("contracts: %s declares no contracts.pacts.%s, so the release would not publish the pact with it", ReleaseConfig, provider)
		}
	}
	if opts.Report != "" {
		checkExcludedReport(t, root, opts.Report, buildExcludedReport(d.Repository, opts.Excluded, sites, uses, positions))
	}
}

// guardListeners fails on a durable listener in the code with no catch-up
// rows, and on a listener a pact names that the code does not declare.
func guardListeners(t *testing.T, sites []ListenerSite, pacts []ConsumerPact) {
	t.Helper()
	pacted := map[string]bool{}
	for _, p := range pacts {
		for _, id := range p.Listeners {
			pacted[id] = true
		}
	}
	inCode := map[string]bool{}
	readAll := true
	for _, s := range sites {
		if s.Problem != "" {
			readAll = false
			t.Errorf("contracts: %s declares an eventstream.Listener, and the guard cannot read its ConsumerID: %s", s.Where, s.Problem)
			continue
		}
		inCode[s.ConsumerID] = true
		if !pacted[s.ConsumerID] {
			t.Errorf("contracts: %s declares the durable listener %s, and no pact holds its catch-up reads; pass it in EventsCalls.Listeners", s.Where, s.ConsumerID)
		}
	}
	if !readAll {
		return
	}
	for _, id := range sortedKeys(pacted) {
		if !inCode[id] {
			t.Errorf("contracts: a pact holds the catch-up reads of the listener %s, which the code does not declare", id)
		}
	}
}

// ScanCalls reads the repository's non-test Go code and returns its call
// sites (name → what it calls) and its library uses (library name → where).
func ScanCalls(root string) (sites map[string]string, uses map[string]string, err error) {
	sites, uses, _, err = scanCalls(root)
	return sites, uses, err
}

// scanCalls is ScanCalls with the positions of every call expression.
func scanCalls(root string) (sites, uses map[string]string, positions callPositions, err error) {
	sites, uses = map[string]string{}, map[string]string{}
	positions = callPositions{sites: map[string][]string{}, uses: map[string][]string{}}
	err = walkGoFiles(root, func(f *ast.File, dir string, fset *token.FileSet) {
		scanFile(f, dir, sites, uses, positions, fset)
	})
	return sites, uses, positions, err
}

// walkGoFiles parses every non-test Go file of the repository (not testdata,
// vendor, hidden directories or nested modules) and hands it to fn with its
// package directory, relative to root.
func walkGoFiles(root string, fn func(f *ast.File, dir string, fset *token.FileSet)) error {
	fset := token.NewFileSet()
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (name == "testdata" || name == "vendor" || name == "node_modules" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			if path != root {
				if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("contracts: parsing %s: %w", path, err)
		}
		rel, _ := filepath.Rel(root, filepath.Dir(path))
		fn(f, filepath.ToSlash(rel), fset)
		return nil
	})
}

// callPositions are where the code makes each call site's and each library
// use's call expressions: name → "<repo-relative file>", one per expression.
type callPositions struct {
	sites, uses map[string][]string
}

func scanFile(f *ast.File, dir string, sites, uses map[string]string, positions callPositions, fset *token.FileSet) {
	imports := map[string]string{} // local name → import path
	for _, imp := range f.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		if path == "testing" {
			return // test support (a testkit), which no binary links
		}
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		imports[name] = path
	}
	at := func(n ast.Node) string {
		p := fset.Position(n.Pos())
		return pathpkg.Join(dir, filepath.Base(p.Filename))
	}
	visit := func(owner string, node ast.Node) {
		ast.Inspect(node, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			path, ok := imports[pkg.Name]
			if !ok {
				return true
			}
			if path == "net/http" && httpCalls[sel.Sel.Name] {
				if prev, seen := sites[owner]; !seen || !strings.Contains(prev, "http."+sel.Sel.Name) {
					sites[owner] = strings.TrimPrefix(prev+", ", ", ") + "http." + sel.Sel.Name
				}
				positions.sites[owner] = append(positions.sites[owner], at(sel))
			}
			for _, lib := range Libraries {
				if !importEndsWith(path, lib.Import) {
					continue
				}
				for _, id := range lib.Idents {
					if sel.Sel.Name == id {
						if _, seen := uses[lib.Name]; !seen {
							uses[lib.Name] = fset.Position(sel.Pos()).String()
						}
						positions.uses[lib.Name] = append(positions.uses[lib.Name], at(sel))
					}
				}
			}
			return true
		})
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			owner := dir + "." + d.Name.Name
			if d.Recv != nil && len(d.Recv.List) > 0 {
				owner = dir + "." + receiverType(d.Recv.List[0].Type) + "." + d.Name.Name
			}
			visit(owner, d)
		default:
			visit(dir+".init", decl)
		}
	}
}

func importEndsWith(path, suffix string) bool {
	return path == suffix || strings.HasSuffix(path, "/"+suffix)
}

func receiverType(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.StarExpr:
		return receiverType(t.X)
	case *ast.IndexExpr:
		return receiverType(t.X)
	case *ast.IndexListExpr:
		return receiverType(t.X)
	case *ast.Ident:
		return t.Name
	}
	return "?"
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
