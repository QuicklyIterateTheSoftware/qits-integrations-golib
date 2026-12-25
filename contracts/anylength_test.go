package contracts

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pact-foundation/pact-go/v2/consumer"
	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
)

// GoldenRow.AnyLength, as the Java kit's GoldenInteraction#anyLength: an array
// named there is matched by type with no length (min 0, no max), its template
// merged from every element the recording holds at any path the pattern names.
// The case is the deployer's listPins: pins is the filtered list, and each
// pin's shas holds one or two versions.

const pinsRecorded = `{"pins":[{"applicationName":"a","shas":["s1"]},{"applicationName":"b","shas":["s2"]}]}`

func pinsOp() Operation {
	op := answerOp(nil, nil, nil)
	op.listFilteredTo = "$.pins"
	return op
}

func pinsAnswer(t *testing.T, recorded string, anyLength []string) any {
	t.Helper()
	body, err := responseBody(pinsOp(), pj(t, recorded), []string{"pins[].applicationName", "pins[].shas"}, nil, anyLength, nil)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func shasRule(t *testing.T, body any) map[string]any {
	t.Helper()
	pins := body.(map[string]any)["pins"].(map[string]any)
	elem := pins["value"].([]any)[0].(map[string]any)
	return elem["shas"].(map[string]any)
}

func TestANestedArrayNamedInAnyLengthHasNoLength(t *testing.T) {
	rule := shasRule(t, pinsAnswer(t, pinsRecorded, []string{"pins[].shas"}))
	if _, ok := rule["max"]; ok || rule["min"] != 0 {
		t.Fatalf("pins[].shas pins a length: %v", rule)
	}
	// Without it the recorded length binds, as before.
	rule = shasRule(t, pinsAnswer(t, pinsRecorded, nil))
	if rule["min"] != 1 || rule["max"] != 1 {
		t.Fatalf("pins[].shas without AnyLength: %v", rule)
	}
}

func TestAnyLengthTakesNestedArraysOfDifferentLengths(t *testing.T) {
	recorded := `{"pins":[{"applicationName":"a","shas":["s1"]},{"applicationName":"b","shas":["s2","s3"]},{"applicationName":"c","shas":[]}]}`
	rule := shasRule(t, pinsAnswer(t, recorded, []string{"$.pins[*].shas"}))
	if _, ok := rule["max"]; ok || rule["min"] != 0 {
		t.Fatalf("rule = %v", rule)
	}
	if _, err := responseBody(pinsOp(), pj(t, recorded), []string{"pins[].applicationName", "pins[].shas"}, nil, nil, nil); err == nil {
		t.Fatal("without AnyLength, nested arrays of different lengths are still refused")
	}
}

func TestAnyLengthWithNoRecordedElementFails(t *testing.T) {
	recorded := `{"pins":[{"applicationName":"a","shas":[]}]}`
	_, err := responseBody(pinsOp(), pj(t, recorded), []string{"pins[].applicationName", "pins[].shas"}, nil, []string{"pins[].shas"}, nil)
	if err == nil || !strings.Contains(err.Error(), "no element recorded") {
		t.Fatalf("err = %v", err)
	}
}

func TestAnyLengthStarStandsForOneKey(t *testing.T) {
	recorded := `{"byApp":{"a":{"shas":["s1"]},"b":{"shas":["s2","s3"]}}}`
	body, err := responseBody(answerOp(nil, nil, nil), pj(t, recorded), []string{"byApp"}, nil, []string{"byApp.*.shas"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, app := range []string{"a", "b"} {
		rule := body.(map[string]any)["byApp"].(map[string]any)[app].(map[string]any)["shas"].(map[string]any)
		if _, ok := rule["max"]; ok || rule["min"] != 0 {
			t.Fatalf("%s: %v", app, rule)
		}
	}
	re, err := anyLengthPattern("byApp.*.shas")
	if err != nil {
		t.Fatal(err)
	}
	if !re.MatchString("$.byApp.a.shas") || re.MatchString("$.byApp.a.b.shas") || re.MatchString("$.byApp.shas") {
		t.Fatalf("pattern %s", re)
	}
}

// childAnyLengthVerification verifies the pact the parent wrote against a
// provider whose pins carry two shas and none.
func childAnyLengthVerification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"pins":[{"applicationName":"x","shas":["p","q"]},{"applicationName":"y","shas":[]}]}`)
	}))
	defer srv.Close()
	Verify(t, Options{
		Provider: "qits-anylength-service",
		Request: provider.VerifyRequest{
			ProviderBaseURL: srv.URL,
			StateHandlers: models.StateHandlers{
				"pins exist": func(bool, models.ProviderState) (models.ProviderStateResponse, error) { return nil, nil },
			},
		},
		PactDirs:  []string{os.Getenv("CHILD_PACTS")},
		ReportDir: os.Getenv("CHILD_REPORTS"),
	})
}

func TestAnyLengthMatchesALongerAndAShorterArray(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		childAnyLengthVerification(t)
		return
	}
	for name, anyLength := range map[string][]string{"any": {"pins[].shas"}, "pinned": nil} {
		t.Run(name, func(t *testing.T) {
			pacts := t.TempDir()
			writePinsPact(t, pacts, pinsAnswer(t, pinsRecorded, anyLength))
			out, err := runChild(t, "TestAnyLengthMatchesALongerAndAShorterArray",
				"CHILD_PACTS="+pacts, "CHILD_REPORTS="+t.TempDir(), DeployedPactsDirEnv+"=")
			if anyLength != nil && err != nil {
				t.Fatalf("two shas and none do not match pins[].shas with no length:\n%s", out)
			}
			if anyLength == nil && (err == nil || !strings.Contains(out, "maximum size of 1")) {
				t.Fatalf("the recorded length did not bind:\n%s", out)
			}
		})
	}
}

func writePinsPact(t *testing.T, dir string, answer any) {
	t.Helper()
	if os.Getenv("PACT_DO_NOT_TRACK") == "" {
		t.Setenv("PACT_DO_NOT_TRACK", "true")
	}
	mock, err := consumer.NewV4Pact(consumer.MockHTTPProviderConfig{
		Consumer: "qits-anylength-consumer", Provider: "qits-anylength-service",
		PactDir: dir, LogDir: filepath.Join(dir, "logs"),
	})
	if err != nil {
		t.Fatal(err)
	}
	err = mock.AddInteraction().Given("pins exist").UponReceiving("list pins").
		WithRequest("GET", "/pins").
		WillRespondWith(200, func(b *consumer.V4ResponseBuilder) {
			b.Header("Content-Type", answerContentType(Operation{}))
			b.JSONBody(answer)
		}).
		ExecuteTest(t, func(c consumer.MockServerConfig) error {
			res, err := http.Get(fmt.Sprintf("http://%s:%d/pins", c.Host, c.Port))
			if err != nil {
				return err
			}
			defer res.Body.Close()
			var v any
			return json.NewDecoder(res.Body).Decode(&v)
		})
	if err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(filepath.Join(dir, "logs"))
	// Verify reads <consumer>_<provider>.json, the repository naming; pact-go writes a hyphen.
	if err := os.Rename(filepath.Join(dir, "qits-anylength-consumer-qits-anylength-service.json"),
		filepath.Join(dir, "qits-anylength-consumer_qits-anylength-service.json")); err != nil {
		t.Fatal(err)
	}
}
