package contracts

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/pact-foundation/pact-go/v2/provider"
)

// Options of a verification.
type Options struct {
	// Provider is the provider's name in the pacts: its repository name, such
	// as "qits-foo-service". Leave it empty in a service: Verify then reads
	// contracts.provider from .config/qits/release.yml, verifies the pacts
	// the consumers PUBLISHED (deployed and rollback versions, fetched with
	// the qits CLI when QITS_DEPLOYED_PACTS_DIR is not set) and fails when
	// there is none.
	Provider string

	// Request is the pact-go request every interaction is verified with:
	// ProviderBaseURL, StateHandlers, BeforeEach, RequestFilter and so on.
	// Verify sets Provider, PactFiles and FilterDescription itself and clears
	// the other pact sources and filters. A zero RequestTimeout becomes
	// DefaultRequestTimeout; it is the limit for every request the verifier
	// sends, the state set-up included. Verify hands the verifier its own copy
	// of StateHandlers, each handler wrapped to time its set-up call.
	Request provider.VerifyRequest

	// PactDirs are the directories whose <consumer>_<provider>.json files are
	// verified. Relative paths are from the test's package directory. For
	// this library's own tests: a service verifies published pacts, never
	// pinned copies.
	PactDirs []string

	// DeployedPactsDir is walked for <consumer>_<provider>.json too; when
	// empty, QITS_DEPLOYED_PACTS_DIR is.
	DeployedPactsDir string

	// Required fails the test when there is no pact to verify, instead of
	// skipping it.
	Required bool

	// ReportDir is where go-<provider>.json goes; when empty,
	// <repository root>/.qits-reports/pact-verification.
	ReportDir string

	// Operations, when set, are the operations the provider serves: only the
	// interactions whose qits-call or qits-event reference names one of them are verified.
	// The others are not run and not reported, only counted. An interaction
	// that names no operation fails, since it cannot be told apart, except an
	// event a scenario publishes (GoldenOptions.Scenarios), which is always
	// verified: it is the provider's own code, served by no route.
	Operations []string

	// Golden is how the provider's golden masters are replayed, the options
	// CheckGoldenMasters gets, PublishedEvents included. A consumer's pact of a
	// published event needs it: Verify sets the state up, sends the recorded
	// request that publishes the event, and holds the payload the provider's
	// code published, never the recorded one, to the pact.
	Golden GoldenOptions
}

// VerifyFunc verifies one request in a test, as pact-go's
// Verifier.VerifyProvider does.
type VerifyFunc func(t *testing.T, request provider.VerifyRequest) error

// Verify verifies every pact against opts.Provider, each interaction in its
// own subtest, and writes the report. It returns what it wrote. With
// opts.Operations set, only the interactions of those operations are verified
// and reported.
//
// A provider-state set-up (a StateHandlers call with setup true) that takes
// longer than the request limit (Options.Request.RequestTimeout, by default
// DefaultRequestTimeout) fails the interaction's subtest with a line naming
// the state, the time it took and the limit, beside pact-go's own error; one
// past half the limit is logged. Teardown calls are not timed.
func Verify(t *testing.T, opts Options) []Execution {
	t.Helper()
	return VerifyWith(t, opts, func(t *testing.T, request provider.VerifyRequest) error {
		// A verifier's native handle is shut down after one run, so each
		// interaction gets its own.
		return provider.NewVerifier().VerifyProvider(t, request)
	})
}

// VerifyWith is Verify with the verifier given: the seam for tests of this
// package, and for a provider that needs to wrap pact-go's call.
func VerifyWith(t *testing.T, opts Options, verify VerifyFunc) []Execution {
	t.Helper()
	deployed := opts.DeployedPactsDir
	if deployed == "" {
		deployed = os.Getenv(DeployedPactsDirEnv)
	}
	if opts.Provider == "" {
		d, err := ReadDeclaration(RepositoryRoot("."))
		if err != nil {
			t.Fatal(err)
		}
		if !d.ProviderDeclared {
			t.Fatalf("contracts: %s declares no contracts.provider, so this repository is no pact provider; declare the name its consumers pact against", ReleaseConfig)
		}
		opts.Provider = d.Provider
		opts.Required = true
		if deployed == "" {
			deployed = FetchDeployedPacts(t, opts.Provider)
		}
	}
	files, err := FindPacts(opts.Provider, opts.PactDirs, deployed)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		if opts.Required {
			t.Fatalf("contracts: no consumer pact against %s (looked for *_%s.json in %v and %s=%q)",
				opts.Provider, opts.Provider, opts.PactDirs, DeployedPactsDirEnv, deployed)
		}
		t.Skipf("contracts: no consumer pact against %s yet: nothing to verify", opts.Provider)
	}
	// pact_ffi reports usage over the network unless told not to; a test never should.
	if os.Getenv("PACT_DO_NOT_TRACK") == "" {
		_ = os.Setenv("PACT_DO_NOT_TRACK", "true")
	}

	executions := []Execution{}
	leftOut := 0
	for _, file := range files {
		pact, err := ReadPact(file)
		if err != nil {
			t.Error(err)
			continue
		}
		for n, interaction := range pact.Interactions {
			if len(opts.Operations) > 0 && interaction.OperationID != "" && !slices.Contains(opts.Operations, interaction.OperationID) {
				leftOut++
				continue
			}
			result := ResultFailed
			t.Run(pact.Consumer+"/"+interaction.Description, func(t *testing.T) {
				if len(opts.Operations) > 0 && interaction.OperationID == "" && !scenarioEvent(interaction) {
					t.Errorf("contracts: the interaction %q in %s names no operationId (qits-call or qits-event), so Options.Operations cannot tell whether it is served", interaction.Description, file)
					return
				}
				if interaction.Description == "" {
					t.Errorf("contracts: an interaction in %s has no description, so it cannot be verified on its own", file)
					return
				}
				request := opts.Request
				request.Provider = opts.Provider
				// The verifier gets a pact holding this interaction alone: it
				// reads the whole file for every run, and a large pact would
				// cost its size once per interaction.
				single, err := singlePact(file, n, t.TempDir())
				if err != nil {
					t.Error(err)
					return
				}
				request.PactFiles = []string{single}
				request.PactDirs = nil
				request.PactURLs = nil
				request.BrokerURL = ""
				request.FilterConsumers = nil
				request.FilterState = ""
				request.FilterNoState = false
				request.FilterDescription = DescriptionFilter(interaction.Description)
				if request.RequestTimeout == 0 {
					request.RequestTimeout = DefaultRequestTimeout
				}
				// State handlers are shared by every interaction; each gets
				// its own wrapped copy, so a set-up is reported in the subtest
				// it belongs to.
				var setUps *setUpWatch
				request.StateHandlers, setUps = watchSetUps(request.StateHandlers, request.RequestTimeout)
				withPublished(t, opts, &request, interaction)
				err = verify(t, request)
				if err != nil && !t.Failed() {
					t.Error(err)
				}
				setUps.report(t)
				if err == nil && !t.Failed() {
					result = ResultOK
				}
			})
			executions = append(executions, Execution{
				Consumer:     Name{pact.Consumer},
				Interactions: []Verified{{Interaction: interaction.Raw, Verification: Verification{result}}},
			})
		}
	}

	if len(opts.Operations) > 0 {
		t.Logf("contracts: %d interactions left out: their operations are not in Options.Operations", leftOut)
	}
	dir := opts.ReportDir
	if dir == "" {
		dir = filepath.Join(RepositoryRoot("."), ReportSubdir)
	}
	path, err := WriteReport(dir, opts.Provider, executions)
	if err != nil {
		t.Error(err)
	} else {
		t.Logf("contracts: %d interactions verified, report in %s", len(executions), path)
	}
	return executions
}

// DescriptionFilter is the verifier's filter for exactly this description.
// libpact_ffi reads the filter as a regular expression and matches it anywhere
// in a description, so it is quoted and anchored.
func DescriptionFilter(description string) string {
	return "^" + regexp.QuoteMeta(description) + "$"
}

// scenarioEvent tells whether i is an event a scenario publishes.
func scenarioEvent(i Interaction) bool { return i.Event != nil && i.Event.Scenario != "" }
