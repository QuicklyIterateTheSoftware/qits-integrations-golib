package contracts

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
)

// A real verification through pact-go and libpact_ffi against a tiny provider.
// testdata/pacts holds two interactions: "get a thing" (needs the state "a
// thing exists"; the provider answers it) and "get a thing (missing)" (the
// provider answers 404 where the pact wants 200). Without the anchored filter
// the first would also run the second and fail with it.

// childRealVerification is TestRealVerificationWithPactGo's child process.
func childRealVerification(t *testing.T) {
	var stateSetUp atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/things/1" && stateSetUp.Load() {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "1", "name": "one"})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	Verify(t, Options{
		Provider: "qits-test-service",
		Request: provider.VerifyRequest{
			ProviderBaseURL: srv.URL,
			StateHandlers: models.StateHandlers{
				"a thing exists": func(setup bool, _ models.ProviderState) (models.ProviderStateResponse, error) {
					stateSetUp.Store(setup)
					return nil, nil
				},
			},
		},
		PactDirs:  []string{"testdata/pacts"},
		ReportDir: os.Getenv("CHILD_REPORTS"),
	})
}

func TestRealVerificationWithPactGo(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		childRealVerification(t)
		return
	}
	dir := t.TempDir()
	out, err := runChild(t, "TestRealVerificationWithPactGo", "CHILD_REPORTS="+dir, DeployedPactsDirEnv+"=")
	if err == nil {
		t.Fatalf("the verification passed although one interaction does not hold:\n%s", out)
	}
	r := readReport(t, filepath.Join(dir, "go-qits-test-service.json"))
	if r.Provider.Name != "qits-test-service" || len(r.Execution) != 2 {
		t.Fatalf("report = %+v\nchild output:\n%s", r, out)
	}
	var got []string
	for _, e := range r.Execution {
		var i struct {
			Description string `json:"description"`
		}
		if err := json.Unmarshal(e.Interactions[0].Interaction, &i); err != nil {
			t.Fatal(err)
		}
		if e.Consumer.Name != "qits-test-consumer" {
			t.Fatalf("consumer = %s", e.Consumer.Name)
		}
		got = append(got, i.Description+"="+e.Interactions[0].Verification.Result)
	}
	want := []string{"get a thing=OK", "get a thing (missing)=failed"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("results = %v, want %v\nchild output:\n%s", got, want, out)
	}
}
