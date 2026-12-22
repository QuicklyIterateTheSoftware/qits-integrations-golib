package contracts

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// RoleFindingsFail makes the findings of the role checks (CheckOpenAPI's
// declarations and CheckRoles) fail the test. A finding is an operation that
// does not say who may call it, or a role the service does not enforce. The
// default holds for every service; false logs the findings as warnings.
var RoleFindingsFail = true

// RoleReportsDir is where the role checks write their findings, relative to
// the repository root: openapi.txt and calls.txt. `go test` hides the log of
// a test that passes, so the notes are read there.
const RoleReportsDir = ".qits-reports/roles"

const (
	// systemRole is admitted to every API (auth.Validator.Middleware), so an
	// operation need not name it, and no refusal is asked of it.
	systemRole = "qits:system"
	// strangerRole is a role nothing admits: a valid token, and no more.
	strangerRole = "qits:contracts-stranger"

	noToken  = "no token"
	anyToken = "any token"
)

// roleCallTimeout ends a call whose handler does not answer.
var roleCallTimeout = 10 * time.Second

// platformRoles are tried on every operation that does not name them, with
// every other role the document names.
var platformRoles = []string{"qits:admin", "qits:admin-agent", "qits:agent", "qits:desk", "qits:desk-admin"}

// RolesOptions say how CheckRoles calls the provider.
type RolesOptions struct {
	// Golden reaches the provider, as for CheckGoldenMasters: BaseURL, and
	// Setup or State. With neither, no allowed role is tried. Use an
	// environment of its own: a role the document misses runs its handler.
	Golden GoldenOptions
	// Authorization returns the Authorization header of a caller holding
	// exactly these roles, e.g. "Bearer " + idp.Mint(t, roles...).
	Authorization func(t *testing.T, roles ...string) string
	// Exceptions are the finer rules the document cannot state, with a
	// reason. The key is "<operationId> <caller>" as a finding prints it (the
	// caller is a role, "no token" or "any token"), or "<operationId>" for all
	// of its calls. One that excuses nothing is a finding.
	Exceptions map[string]string
	// File is the document, relative to the repository root; OpenAPIFile
	// when empty.
	File string
}

// CheckRoles holds the roles the OpenAPI document names to the running
// provider (see the README for how a document names them):
//
//   - Refusals, on every operation and subtree: no token answers 401, and a
//     valid token with every role but the named ones 403. These requests carry
//     placeholder path params and no body.
//   - Allowed callers, on operations with a golden master: each named role
//     alone sends the recorded request and is not refused. It runs the
//     handler, so nothing but a recorded request is sent.
//
// An operation that says nothing of its callers is not called: CheckOpenAPI
// reports it. qits:system is admitted everywhere, so no refusal is asked of it.
func CheckRoles(t *testing.T, opts RolesOptions) {
	t.Helper()
	if opts.Golden.BaseURL == "" || opts.Authorization == nil {
		t.Fatal("contracts: RolesOptions needs Golden.BaseURL and Authorization")
	}
	c := &roleCheck{opts: opts, used: map[string]bool{}}
	doc := readOpenAPI(t, opts.File)
	c.known = slices.Clone(platformRoles)
	for _, op := range doc.operations {
		c.known = append(c.known, op.roles...)
	}
	slices.Sort(c.known)
	c.known = slices.Compact(c.known)

	golden := c.recorded(t)
	var undeclared, unproven []string
	for _, op := range doc.operations {
		if op.gap() != "" {
			undeclared = append(undeclared, op.name())
			continue
		}
		c.refusals(t, op)
		if rec, ok := golden[op.id]; ok && op.id != "" {
			c.allowed(t, op, rec)
		} else {
			unproven = append(unproven, op.name())
		}
	}
	for _, f := range c.findings {
		c.report.find("%s [%s]: %s", f.op, strings.Join(f.callers, ", "), f.text)
	}
	for _, key := range sortedKeys(opts.Exceptions) {
		switch reason := opts.Exceptions[key]; {
		case strings.TrimSpace(reason) == "":
			c.report.find("the exception %q has no reason", key)
		case !c.used[key]:
			c.report.find("the exception %q excuses nothing; remove it", key)
		default:
			c.report.note("exception: %s: %s", key, reason)
		}
	}
	c.report.list("not called, as they do not say who may call them", undeclared)
	c.report.list("allowed callers not tried, as no golden master records them", unproven)
	c.report.finish(t, "calls.txt")
}

type roleCheck struct {
	opts     RolesOptions
	known    []string
	used     map[string]bool
	findings []callerFinding
	report   roleReport
}

// callerFinding is one answer of an operation and the callers that got it.
type callerFinding struct {
	op, text string
	callers  []string
}

// finding files a finding on op for one caller, unless an exception covers it.
func (c *roleCheck) finding(op operation, caller, format string, args ...any) {
	excused := false
	for _, key := range []string{op.key(), op.key() + " " + caller} {
		if _, ok := c.opts.Exceptions[key]; ok {
			c.used[key], excused = true, true
		}
	}
	if excused {
		return
	}
	text := fmt.Sprintf(format, args...)
	for i, f := range c.findings {
		if f.op == op.name() && f.text == text {
			c.findings[i].callers = append(f.callers, caller)
			return
		}
	}
	c.findings = append(c.findings, callerFinding{op.name(), text, []string{caller}})
}

// refusals asks op for the refusals its declaration promises.
func (c *roleCheck) refusals(t *testing.T, op operation) {
	if op.open != nil {
		return
	}
	if got := c.probe(t, op); got != "401" {
		c.finding(op, noToken, "answered %s, want 401", got)
	}
	if op.anyCaller != nil {
		return
	}
	if got := c.probe(t, op, strangerRole); got != "403" {
		c.finding(op, anyToken, "a valid token without any of its roles answered %s, want 403", got)
		return // the other roles would answer the same
	}
	var others []string
	for _, role := range c.known {
		if role != systemRole && !slices.Contains(op.roles, role) {
			others = append(others, role)
		}
	}
	if len(others) == 0 || c.probe(t, op, others...) == "403" {
		return
	}
	single := false
	for _, role := range others {
		if got := c.probe(t, op, role); got != "403" {
			single = true
			c.finding(op, role, "not named in the document, and answered %s, want 403", got)
		}
	}
	if !single {
		c.finding(op, anyToken, "a token with all of %s is not refused", strings.Join(others, ", "))
	}
}

// probe calls op without a recorded request and returns the status, or why
// there is none. Without roles it sends no token.
func (c *roleCheck) probe(t *testing.T, op operation, roles ...string) string {
	target := strings.TrimRight(c.opts.Golden.BaseURL, "/") + pathParam.ReplaceAllString(op.path, "x")
	req, err := http.NewRequest(op.method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(roles) > 0 {
		req.Header.Set("Authorization", c.opts.Authorization(t, roles...))
	}
	status, _, err := sendForStatus(t, req)
	if err != nil {
		return "nothing (" + err.Error() + ")"
	}
	return fmt.Sprint(status)
}

type recordedCall struct {
	state goldenState
	op    goldenOperation
}

// recorded is one golden master per operation, by operationId: the first that
// succeeded, else the first that was not refused.
func (c *roleCheck) recorded(t *testing.T) map[string]recordedCall {
	out := map[string]recordedCall{}
	if c.opts.Golden.Setup == nil && c.opts.Golden.State == nil {
		return out
	}
	index, _, _ := readGoldenIndex(t, c.opts.Golden)
	for _, state := range index.States {
		for _, op := range state.Operations {
			if refused(op.Status) || (len(c.opts.Golden.Operations) > 0 && !slices.Contains(c.opts.Golden.Operations, op.OperationID)) {
				continue
			}
			if have, ok := out[op.OperationID]; !ok || (have.op.Status >= 400 && op.Status < 400) {
				out[op.OperationID] = recordedCall{state, op}
			}
		}
	}
	return out
}

// allowed sends op's recorded request once for each caller it names, its
// state set up afresh each time.
func (c *roleCheck) allowed(t *testing.T, op operation, rec recordedCall) {
	callers := op.roles
	if op.open != nil {
		callers = []string{noToken}
	} else if op.anyCaller != nil {
		callers = []string{anyToken}
	}
	for _, caller := range callers {
		t.Run(op.key()+"/"+caller, func(t *testing.T) {
			base, params, _ := setUpState(t, c.opts.Golden, rec.state)
			req := goldenRequest(t, c.opts.Golden, base, params, rec.state, rec.op)
			// The caller is the one under test, not the recorded one.
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			switch caller {
			case noToken:
			case anyToken:
				req.Header.Set("Authorization", c.opts.Authorization(t, strangerRole))
			default:
				req.Header.Set("Authorization", c.opts.Authorization(t, caller))
			}
			got, why, err := sendForStatus(t, req)
			if err != nil {
				c.finding(op, caller, "the recorded request got no answer: %v", err)
			} else if refused(got) || got >= 500 {
				c.finding(op, caller, "named in the document, and the request recorded in the state %q answered %d: %s", rec.state.Name, got, why)
			}
		})
	}
}

func refused(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

// sendForStatus sends req and follows no redirect. It returns the status and,
// of an error answer, the start of its body. It reads no other body, which may
// be a stream without an end.
func sendForStatus(t *testing.T, req *http.Request) (int, string, error) {
	ctx, cancel := context.WithTimeout(t.Context(), roleCallTimeout)
	defer cancel()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req.WithContext(ctx))
	if err != nil {
		if e, ok := err.(*url.Error); ok {
			err = e.Err // without the URL, the finding names the operation
		}
		return 0, "", err
	}
	defer res.Body.Close()
	if res.StatusCode < 400 {
		return res.StatusCode, "", nil
	}
	why, _ := io.ReadAll(io.LimitReader(res.Body, 200))
	return res.StatusCode, strings.Join(strings.Fields(string(why)), " "), nil
}

// roleReport collects the findings and notes of one role check.
type roleReport struct {
	findings, notes []string
}

func (r *roleReport) find(format string, args ...any) {
	r.findings = append(r.findings, fmt.Sprintf(format, args...))
}

func (r *roleReport) note(format string, args ...any) {
	r.notes = append(r.notes, fmt.Sprintf(format, args...))
}

func (r *roleReport) list(what string, names []string) {
	if len(names) > 0 {
		r.note("%s (%d): %s", what, len(names), strings.Join(names, ", "))
	}
}

// finish fails with the findings, or logs them (RoleFindingsFail), and writes
// them to RoleReportsDir.
func (r *roleReport) finish(t *testing.T, file string) {
	t.Helper()
	var text strings.Builder
	fmt.Fprintf(&text, "findings: %d\n", len(r.findings))
	for _, f := range r.findings {
		fmt.Fprintf(&text, "%s\n", f)
		if RoleFindingsFail {
			t.Errorf("contracts: roles: %s", f)
		} else {
			t.Logf("contracts: WARNING: roles: %s", f)
		}
	}
	for _, n := range r.notes {
		fmt.Fprintf(&text, "note: %s\n", n)
		t.Logf("contracts: roles: %s", n)
	}
	path := filepath.Join(RepositoryRoot("."), filepath.FromSlash(RoleReportsDir), file)
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err == nil {
		err = os.WriteFile(path, []byte(text.String()), 0o644)
	}
	if err != nil {
		t.Logf("contracts: writing the role report: %v", err)
	}
}
