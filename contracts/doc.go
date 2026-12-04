// Package contracts verifies the consumer pacts against a Go provider, with
// pact-go (the official library: CGO and libpact_ffi 0.5.x), and writes the
// verification report the platform reads.
//
// One call in a provider test:
//
//	func TestConsumerPacts(t *testing.T) {
//		srv := httptest.NewServer(handler)
//		defer srv.Close()
//		contracts.Verify(t, contracts.Options{
//			Provider: "qits-foo-service", // the repository name
//			Request: provider.VerifyRequest{
//				ProviderBaseURL: srv.URL,
//				StateHandlers:   states,
//			},
//			PactDirs: []string{"testdata/pacts"},
//		})
//	}
//
// # Which pacts
//
// Pact files are named by repository name, <consumer>_<provider>.json. Verify
// takes every such file whose name ends in _<provider>.json:
//
//   - directly in each of Options.PactDirs (not in subdirectories), as the
//     Java providers take pacts/<consumer>_<provider>.json off the classpath;
//   - anywhere under QITS_DEPLOYED_PACTS_DIR (or Options.DeployedPactsDir),
//     laid out as <dir>/<consumer-repo>/<pactVersion>/<consumer>_<provider>.json.
//     The release gate sets it after `qits artifacts fetch deployed-pacts`. A
//     directory that is named but missing fails the test: a gate told to verify
//     deployed pacts and given none must not pass.
//
// No pact at all skips the test, or fails it when Options.Required is set. Set
// Required once the first consumer pins a pact against the provider.
//
// # The report
//
// pact-go writes no verification report and tells only whether the whole run
// passed. So Verify runs each interaction on its own (one subtest each, with
// VerifyRequest.FilterDescription set to that interaction's description,
// anchored and quoted) and writes the result to
// <repository root>/.qits-reports/pact-verification/go-<provider>.json, in the
// shape Pact-JVM's JsonReporter writes:
//
//	{"provider": {"name": "qits-foo-service"},
//	 "execution": [
//	   {"consumer": {"name": "qits-landing-app"},
//	    "interactions": [
//	      {"interaction": { ...as the pact file holds it... },
//	       "verification": {"result": "OK"}}]}]}
//
// One execution per interaction; result "OK" or "failed". A report already in
// the directory is appended to, as Pact-JVM does; a reader counts the last entry
// of an interaction. The repository root is the nearest directory above the test
// that holds .git, else go.mod.
//
// Two interactions of one pact file with the same description cannot be told
// apart by the filter: they run together and share one result.
//
// # Building
//
// The package links libpact_ffi (pact-go's cgo flags look in /usr/local/lib and
// /opt/pact/lib). The ci-slot image has it. Elsewhere, install it there, or point
// CGO_LDFLAGS (-L<dir>) and LD_LIBRARY_PATH at the directory that holds it.
package contracts
