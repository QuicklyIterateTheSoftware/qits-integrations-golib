package contracts

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
)

// setUpOptions verifies pactA (two interactions) against qits-x-service with
// the handlers and the limit given.
func setUpOptions(t *testing.T, handlers models.StateHandlers, limit time.Duration) Options {
	dir := os.Getenv("CHILD_PACTS")
	if dir == "" {
		dir = t.TempDir()
		write(t, filepath.Join(dir, "qits-a-app_qits-x-service.json"), pactA)
	}
	return Options{
		Provider:         "qits-x-service",
		PactDirs:         []string{dir},
		DeployedPactsDir: "",
		ReportDir:        t.TempDir(),
		Request:          provider.VerifyRequest{StateHandlers: handlers, RequestTimeout: limit},
	}
}

// setUp calls the state "a thing exists" as the verifier's /__setup does.
func setUp(r provider.VerifyRequest) error {
	_, err := r.StateHandlers["a thing exists"](true, models.ProviderState{Name: "a thing exists"})
	return err
}

func TestVerifyFillsAZeroRequestTimeoutAndKeepsASetOne(t *testing.T) {
	t.Setenv(DeployedPactsDirEnv, "")
	for _, c := range []struct{ set, want time.Duration }{{0, DefaultRequestTimeout}, {5 * time.Second, 5 * time.Second}} {
		var got []time.Duration
		VerifyWith(t, setUpOptions(t, nil, c.set), func(t *testing.T, r provider.VerifyRequest) error {
			got = append(got, r.RequestTimeout)
			if r.StateHandlers != nil {
				t.Errorf("no state handlers became %v", r.StateHandlers)
			}
			return nil
		})
		if !reflect.DeepEqual(got, []time.Duration{c.want, c.want}) {
			t.Errorf("RequestTimeout %v reached the verifier as %v, want %v", c.set, got, c.want)
		}
	}
}

func TestAFastSetUpPassesAndTheCallersHandlersAreKept(t *testing.T) {
	t.Setenv(DeployedPactsDirEnv, "")
	var calls []bool
	handler := func(setup bool, _ models.ProviderState) (models.ProviderStateResponse, error) {
		calls = append(calls, setup)
		return models.ProviderStateResponse{"id": 1}, nil
	}
	handlers := models.StateHandlers{"a thing exists": handler}
	before := reflect.ValueOf(handlers["a thing exists"]).Pointer()
	var seen []models.StateHandlers
	executions := VerifyWith(t, setUpOptions(t, handlers, time.Second), func(t *testing.T, r provider.VerifyRequest) error {
		seen = append(seen, r.StateHandlers)
		if err := setUp(r); err != nil {
			return err
		}
		_, err := r.StateHandlers["a thing exists"](false, models.ProviderState{Name: "a thing exists"})
		return err
	})
	for _, e := range executions {
		if e.Interactions[0].Verification.Result != ResultOK {
			t.Errorf("a fast set-up failed: %+v", e)
		}
	}
	if !reflect.DeepEqual(calls, []bool{true, false, true, false}) {
		t.Errorf("the handler was called %v", calls)
	}
	if len(handlers) != 1 || reflect.ValueOf(handlers["a thing exists"]).Pointer() != before {
		t.Errorf("the caller's handlers were changed: %v", handlers)
	}
	if len(seen) != 2 || reflect.ValueOf(seen[0]).Pointer() == reflect.ValueOf(handlers).Pointer() ||
		reflect.ValueOf(seen[0]).Pointer() == reflect.ValueOf(seen[1]).Pointer() {
		t.Errorf("each interaction is not handed a map of its own")
	}
}

// childSlowSetUp is TestASlowSetUpFailsNamingTheStateAndTheLimit's child
// process: the set-up of the first interaction outlasts the 50 ms limit, and
// in the second the verifier gives up while the set-up still runs.
func childSlowSetUp(t *testing.T) {
	started := make(chan struct{}, 2)
	handler := func(bool, models.ProviderState) (models.ProviderStateResponse, error) {
		started <- struct{}{}
		time.Sleep(100 * time.Millisecond)
		return nil, nil
	}
	VerifyWith(t, setUpOptions(t, models.StateHandlers{"a thing exists": handler}, 50*time.Millisecond),
		func(t *testing.T, r provider.VerifyRequest) error {
			if r.FilterDescription == "^list things$" {
				err := setUp(r)
				<-started
				return err
			}
			go func() { _ = setUp(r) }()
			<-started
			return nil
		})
	// The abandoned set-up ends after its subtest did; it must not touch it.
	time.Sleep(150 * time.Millisecond)
}

func TestASlowSetUpFailsNamingTheStateAndTheLimit(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		childSlowSetUp(t)
		return
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "qits-a-app_qits-x-service.json"), pactA)
	out, err := runChild(t, "TestASlowSetUpFailsNamingTheStateAndTheLimit", "CHILD_PACTS="+dir, DeployedPactsDirEnv+"=")
	if err == nil {
		t.Fatalf("the test passed with a set-up past the limit:\n%s", out)
	}
	for _, want := range []string{
		`--- FAIL: TestASlowSetUpFailsNamingTheStateAndTheLimit/qits-a-app/list_things`,
		`setting up the provider state "a thing exists" took 1`,
		`past the verifier's limit of 50ms for one request (Options.Request.RequestTimeout); the verifier gave up on it`,
		`--- FAIL: TestASlowSetUpFailsNamingTheStateAndTheLimit/qits-a-app/delete_a_thing`,
		`setting up the provider state "a thing exists" was still running after`,
		`its limit for one request is 50ms (Options.Request.RequestTimeout)`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "panic") {
		t.Errorf("the abandoned set-up panicked:\n%s", out)
	}
}

func TestASetUpPastHalfTheLimitIsLoggedOnly(t *testing.T) {
	handlers, w := watchSetUps(models.StateHandlers{"s": func(bool, models.ProviderState) (models.ProviderStateResponse, error) {
		time.Sleep(60 * time.Millisecond)
		return nil, nil
	}}, 100*time.Millisecond)
	if _, err := handlers["s"](true, models.ProviderState{Name: "s"}); err != nil {
		t.Fatal(err)
	}
	t.Run("report", func(t *testing.T) {
		w.report(t)
	})
}
