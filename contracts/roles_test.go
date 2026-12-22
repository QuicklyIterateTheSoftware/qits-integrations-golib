package contracts

import (
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// roleRoute is a route of the demo provider and the roles its code admits:
// none is any valid token, "open" no token at all.
type roleRoute struct {
	pattern string
	roles   []string
}

var roleRoutes = []roleRoute{
	{"GET /things", []string{"qits:admin", "qits:agent"}},
	{"POST /things/{id}", []string{"qits:admin"}},
	{"GET /hello", []string{"open"}},
	{"GET /me", nil},
	{"/git/", []string{"qits:git"}},
}

const rolesDoc = `paths:
  /things:
    get:
      operationId: listThings
      security: [{ SecurityScheme: ["qits:admin", "qits:agent"] }]
  /things/{id}:
    post:
      operationId: renameThing
      security: [{ SecurityScheme: ["qits:admin"] }]
  /hello:
    get: { operationId: hello, x-qits-open: a greeting }
  /me:
    get: { operationId: me, x-qits-any-caller: the caller's own data }
x-qits-subtrees:
  /git/:
    get:
      operationId: gitRead
      security: [{ SecurityScheme: ["qits:git"] }]
`

const rolesIndex = `{"formatVersion":1,"provider":"qits-demo","states":[{"name":"s","slug":"s","params":{"id":"1"},"operations":[
{"operationId":"listThings","method":"GET","path":"/things","status":200},
{"operationId":"renameThing","method":"POST","path":"/things/{id}","status":404},
{"operationId":"renameThing","method":"POST","path":"/things/{id}","headers":{"Authorization":"Bearer qits:system"},"status":204},
{"operationId":"hello","method":"GET","path":"/hello","status":200},
{"operationId":"me","method":"GET","path":"/me","status":200}]}]}`

func registerRoles(m Mux, routes []roleRoute, handler http.HandlerFunc) {
	for _, route := range routes {
		m.HandleFunc(route.pattern, func(w http.ResponseWriter, r *http.Request) {
			held := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ",")
			admits := func(role string) bool { return role == systemRole || slices.Contains(route.roles, role) }
			switch {
			case slices.Contains(route.roles, "open"):
			case held[0] == "":
				http.Error(w, "who are you", 401)
				return
			case route.roles != nil && !slices.ContainsFunc(held, admits):
				http.Error(w, "not you", 403)
				return
			}
			handler(w, r)
		})
	}
}

// findingsWarn has the role checks log their findings, so a test can read them.
func findingsWarn(t *testing.T) {
	RoleFindingsFail = false
	t.Cleanup(func() { RoleFindingsFail = true })
}

// checkRoles runs both role checks on doc against routes and returns their
// reports.
func checkRoles(t *testing.T, doc string, routes []roleRoute, change func(*RolesOptions)) (openapi, calls string) {
	t.Helper()
	findingsWarn(t)
	fakeRepo(t, map[string]string{OpenAPIFile: doc})
	ok := func(http.ResponseWriter, *http.Request) {}
	CheckOpenAPI(t, OpenAPIOptions{Register: func(m Mux) { registerRoles(m, routes, ok) }})
	mux := http.NewServeMux()
	registerRoles(mux, routes, ok)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	opts := RolesOptions{
		Golden: GoldenOptions{
			BaseURL: srv.URL,
			FS:      fstest.MapFS{"golden-masters/index.json": {Data: []byte(rolesIndex)}},
			Setup:   func(*testing.T, string) map[string]any { return map[string]any{"id": "1"} },
		},
		Authorization: func(_ *testing.T, roles ...string) string { return "Bearer " + strings.Join(roles, ",") },
	}
	if change != nil {
		change(&opts)
	}
	CheckRoles(t, opts)
	read := func(name string) string {
		raw, err := os.ReadFile(RoleReportsDir + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	return read("openapi.txt"), read("calls.txt")
}

func findingsOf(report string) []string {
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(report), "\n")[1:] {
		if !strings.HasPrefix(line, "note: ") {
			out = append(out, line)
		}
	}
	return out
}

func wantFindings(t *testing.T, report string, want ...string) {
	t.Helper()
	got := findingsOf(report)
	if len(got) != len(want) {
		t.Errorf("%d findings, want %d:\n%s", len(got), len(want), report)
		return
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Errorf("finding %d is\n%s\nwant\n%s", i, got[i], want[i])
		}
	}
}

func TestRolesHold(t *testing.T) {
	openapi, calls := checkRoles(t, rolesDoc, roleRoutes, nil)
	wantFindings(t, openapi)
	wantFindings(t, calls)
	if !strings.Contains(calls, "allowed callers not tried, as no golden master records them (1): gitRead (GET /git/)") {
		t.Errorf("the untried operation is not listed:\n%s", calls)
	}
}

func TestRolesWithoutGoldenMasters(t *testing.T) {
	_, calls := checkRoles(t, rolesDoc, roleRoutes, func(o *RolesOptions) { o.Golden = GoldenOptions{BaseURL: o.Golden.BaseURL} })
	wantFindings(t, calls)
	if !strings.Contains(calls, "as no golden master records them (5): ") {
		t.Errorf("the untried operations are not listed:\n%s", calls)
	}
}

func TestRolesThatDoNotHoldAreReported(t *testing.T) {
	doc := strings.NewReplacer(
		`["qits:admin", "qits:agent"]`, `["qits:admin", "qits:desk"]`, // agent is missing, desk is wrong
		"x-qits-any-caller: the caller's own data", "x-qits-open: wrong",
	).Replace(rolesDoc)
	routes := slices.Clone(roleRoutes)
	routes[4] = roleRoute{"/git/", nil} // any valid token
	openapi, calls := checkRoles(t, doc, routes, nil)
	wantFindings(t, openapi)
	wantFindings(t, calls,
		`me (GET /me) [no token]: named in the document, and the request recorded in the state "s" answered 401: who are you`,
		`listThings (GET /things) [qits:agent]: not named in the document, and answered 200, want 403`,
		`listThings (GET /things) [qits:desk]: named in the document, and the request recorded in the state "s" answered 403: not you`,
		`gitRead (GET /git/) [any token]: a valid token without any of its roles answered 200, want 403`)
}

func TestAnOpenOperationThatNamesRolesIsReported(t *testing.T) {
	routes := slices.Clone(roleRoutes)
	routes[1] = roleRoute{"POST /things/{id}", []string{"open"}}
	_, calls := checkRoles(t, rolesDoc, routes, nil)
	wantFindings(t, calls,
		"renameThing (POST /things/{id}) [no token]: answered 200, want 401",
		"renameThing (POST /things/{id}) [any token]: ")
}

func TestCallersWithTheSameAnswerAreOneFinding(t *testing.T) {
	routes := slices.Clone(roleRoutes)
	routes[1] = roleRoute{"POST /things/{id}", []string{"qits:admin", "qits:agent", "qits:desk"}}
	_, calls := checkRoles(t, rolesDoc, routes, nil)
	wantFindings(t, calls, "renameThing (POST /things/{id}) [qits:agent, qits:desk]: not named in the document, and answered 200, want 403")
}

func TestRoleExceptions(t *testing.T) {
	doc := strings.Replace(rolesDoc, `["qits:admin", "qits:agent"]`, `["qits:admin", "qits:desk"]`, 1)
	_, calls := checkRoles(t, doc, roleRoutes, func(o *RolesOptions) {
		o.Exceptions = map[string]string{
			"listThings qits:agent":  "a finer rule",
			"listThings qits:desk":   " ",
			"renameThing qits:agent": "nothing to excuse",
			"me":                     "nothing here either",
		}
	})
	wantFindings(t, calls,
		`the exception "listThings qits:desk" has no reason`,
		`the exception "me" excuses nothing`,
		`the exception "renameThing qits:agent" excuses nothing`)
	if !strings.Contains(calls, "note: exception: listThings qits:agent: a finer rule") {
		t.Errorf("the exception is not listed:\n%s", calls)
	}

	_, calls = checkRoles(t, doc, roleRoutes, func(o *RolesOptions) { o.Exceptions = map[string]string{"listThings": "all of it"} })
	wantFindings(t, calls)
}

func TestWhatTheDocumentMustSay(t *testing.T) {
	findingsWarn(t)
	doc := `security: [{ bearer: [] }]
paths:
  /a:
    get: { operationId: silent }
    put: { operationId: twice, x-qits-open: a, x-qits-any-caller: b }
    post: { operationId: openNoReason, x-qits-open: "" }
    delete: { operationId: callerNoReason, x-qits-any-caller: " " }
    patch: { operationId: unreadable, security: nonsense }
  /single:
    get: { operationId: single, security: [{ x: [r] }, { y: [r, q] }] }
x-qits-subtrees:
  /gone/:
    get: { x-qits-open: nothing serves it }
`
	fakeRepo(t, map[string]string{OpenAPIFile: doc})
	CheckOpenAPI(t, OpenAPIOptions{Register: func(m Mux) {
		for _, pattern := range []string{"GET /a", "PUT /a", "POST /a", "DELETE /a", "PATCH /a", "/single", "host.test/tree/"} {
			m.HandleFunc(pattern, func(http.ResponseWriter, *http.Request) {})
		}
	}})
	raw, err := os.ReadFile(RoleReportsDir + "/openapi.txt")
	if err != nil {
		t.Fatal(err)
	}
	wantFindings(t, string(raw),
		"silent (GET /a): names no roles",
		"twice (PUT /a): names its callers twice",
		"openNoReason (POST /a): has an x-qits-open without a reason",
		"callerNoReason (DELETE /a): has an x-qits-any-caller without a reason",
		"unreadable (PATCH /a): its callers cannot be read",
		"GET /gone/: the subtree's method has no operationId",
		"the route /tree/ has no method",
		"x-qits-subtrees declares /gone/, and no route without a method serves it")

	// Nothing is asked of an operation whose callers are not known.
	CheckRoles(t, RolesOptions{
		Golden:        GoldenOptions{BaseURL: "http://127.0.0.1:1"},
		Authorization: func(*testing.T, ...string) string { return "" },
		Exceptions:    map[string]string{"single": "down", "GET /gone/": "nothing"},
	})
	if raw, err = os.ReadFile(RoleReportsDir + "/calls.txt"); err != nil {
		t.Fatal(err)
	}
	wantFindings(t, string(raw), `the exception "GET /gone/" excuses nothing`)
	if !strings.Contains(string(raw), "note: not called, as they do not say who may call them (5): silent (GET /a), ") {
		t.Errorf("the undeclared operations are not listed:\n%s", raw)
	}
}

// A handler that answers nothing is a finding, not a hang, and a stream
// without an end is not read.
func TestAnOperationThatDoesNotAnswer(t *testing.T) {
	findingsWarn(t)
	defer func(d time.Duration) { roleCallTimeout = d }(roleCallTimeout)
	roleCallTimeout = 200 * time.Millisecond
	fakeRepo(t, map[string]string{OpenAPIFile: rolesDoc})
	mux := http.NewServeMux()
	registerRoles(mux, roleRoutes, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hello" {
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	CheckRoles(t, RolesOptions{
		Golden: GoldenOptions{
			BaseURL:    srv.URL,
			FS:         fstest.MapFS{"golden-masters/index.json": {Data: []byte(rolesIndex)}},
			Setup:      func(*testing.T, string) map[string]any { return map[string]any{"id": "1"} },
			Operations: []string{"hello", "me"},
		},
		Authorization: func(_ *testing.T, roles ...string) string { return "Bearer " + strings.Join(roles, ",") },
	})
	raw, err := os.ReadFile(RoleReportsDir + "/calls.txt")
	if err != nil {
		t.Fatal(err)
	}
	wantFindings(t, string(raw), "me (GET /me) [any token]: the recorded request got no answer: context deadline exceeded")
}
