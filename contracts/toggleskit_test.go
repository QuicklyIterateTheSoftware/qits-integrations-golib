package contracts

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var togglesMasters = os.DirFS(must(filepath.Abs("testdata/golden-masters/qits-toggles")))

// fakeTogglesCalls asks what toggles.PactBool asks: GET with the bearer, a
// JSON true or false back, an error for any other status.
var fakeTogglesCalls = TogglesCalls{
	Bool: func(ctx context.Context, c *http.Client, base, authorization, slug string) (bool, error) {
		req, _ := http.NewRequestWithContext(ctx, "GET", base+"/toggles/api/toggle/"+slug+"/boolean", nil)
		req.Header.Set("Authorization", authorization)
		res, err := c.Do(req)
		if err != nil {
			return false, err
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK {
			return false, fmt.Errorf("status %d", res.StatusCode)
		}
		return strings.TrimSpace(string(body)) == "true", nil
	},
}

func TestTogglesPactHoldsTheReads(t *testing.T) {
	root := fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease + "    qits-toggles-service: { packages: [maven] }\n"})
	t.Setenv(UpdateEnv, "true")
	p := TogglesPact(t, togglesMasters, fakeTogglesCalls, "toggles-smoke", "toggles-smoke")
	if len(p.Rows) != 2 {
		t.Fatalf("%d rows, want one per slug and the undeclared one", len(p.Rows))
	}
	p.Run(t)
	if t.Failed() {
		return
	}
	raw, err := os.ReadFile(filepath.Join(root, PactsDir, "qits-demo-service_qits-integrations-golib_qits-toggles-service.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"toggles.Client: getToggleBoolean (toggles-smoke)"`,
		`"toggles.Client: getToggleBoolean (an undeclared slug)"`,
		`"/toggles/api/toggle/toggles-smoke/boolean"`,
		`"/toggles/api/toggle/${slug}/boolean"`, `"status": 400`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the pact lacks %s:\n%s", want, raw)
		}
	}
}

// A slug qits-toggles records no state for fails, naming the state it needs.
func TestTogglesPactWantsTheSlugsState(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		fakeRepo(t, map[string]string{ReleaseConfig: declaredRelease})
		TogglesPact(t, togglesMasters, fakeTogglesCalls, "workspaces-go")
		return
	}
	out, err := runChild(t, "TestTogglesPactWantsTheSlugsState")
	if want := "needs provider state 'toggle workspaces-go is declared'"; err == nil || !strings.Contains(out, want) {
		t.Errorf("the kit did not say %q:\n%s", want, out)
	}
}

// The guard wants the toggle reads in a pact when the code uses toggles.New.
func TestGuardWantsTheToggleReads(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		fakeRepo(t, map[string]string{
			ReleaseConfig: declaredRelease + "    qits-toggles-service: { packages: [maven] }\n",
			"main.go":     "package main\n\nimport \"example.test/qits-integrations-golib/toggles\"\n\nvar _, _ = toggles.New(toggles.Options{})\n",
		})
		var pacts []ConsumerPact
		if os.Getenv("CHILD_PASS") != "" {
			pacts = append(pacts, TogglesPact(t, togglesMasters, fakeTogglesCalls, "toggles-smoke"))
		}
		Guard(t, GuardOptions{Pacts: pacts})
		return
	}
	out, err := runChild(t, "TestGuardWantsTheToggleReads")
	if want := "uses toggles.New, which calls qits-toggles-service getToggleBoolean, and no pact holds that operation"; err == nil || !strings.Contains(out, want) {
		t.Errorf("the guard did not say %q:\n%s", want, out)
	}
	if out, err := runChild(t, "TestGuardWantsTheToggleReads", "CHILD_PASS=1"); err != nil {
		t.Fatalf("the guard failed with the toggle reads:\n%s", out)
	}
}
