// Package contracts is a Go service's contract tooling, the same as the Java
// and JS services have, with pact-go (the official library: CGO and
// libpact_ffi 0.5.x). A service declares its contracts in the contracts
// section of .config/qits/release.yml (ReadDeclaration) and calls:
//
//   - Verify: the provider verifies the pacts its consumers PUBLISHED, for
//     every deployed and rollback version, and writes the verification report.
//   - ConsumerPact.Run, IdpPact, EventsPact: the service's own pacts, built
//     from the providers' golden masters (GoldenMasters.Pact), written by tests
//     to pacts/ and published by the release as the same maven packages a
//     Java consumer publishes.
//     A list the consumer reads is bound as copies of one template, unless
//     GoldenRow and GoldenEvent name it in Exact (its values, in order),
//     KeepsElements (each recorded element by its own shape) or AnyLength.
//   - Guard: fails when an outbound call has no pact (the Java call-guard
//     tests, the JS lint rule), or an event a durable listener subscribes to
//     has no message pact bound to the listener (GoldenEvent.Listener).
//     GuardOptions.Excluded lets either pass, with a reason. With
//     GuardOptions.Report set (conventionally ExcludedCallsFile,
//     docs/excluded-calls.json) it also holds a committed report
//     of the calls it lets through: each Excluded call site and library use and
//     each used exempt Library, with its reason, the file:line of its
//     call expressions and their count (net/http request-building calls in a
//     call site, references to a library's entry points), an exclusion that
//     matches nothing marked "stale". A copy goes to
//     .qits-reports/excluded-calls.json.
//   - CheckGoldenMasters: replays golden-masters/ against the provider, or,
//     with GoldenOptions.FS, a golden-masters module read-only.
//     With GoldenOptions.PublishedEvents it records the payloads of published
//     events too; a consumer builds its message pact from them
//     (GoldenMasters.EventPact), and Verify holds what the provider's code
//     publishes to it (Options.Golden).
//     With GoldenOptions.AnswersHeldElsewhere it records the events only,
//     beside a test of the provider's own that holds the answers.
//   - CheckOpenAPI: holds docs/openapi.yml to the routes, and fails on an
//     operation that does not say who may call it. It also checks the
//     operations that are commands of the qits CLI (x-qits-action) and holds
//     them to docs/actions.lock.json.
//   - CheckRoles: holds the roles docs/openapi.yml names to the running
//     provider.
//
// Golden masters, pacts, the excluded-calls report and the actions lock file are
// rewritten with QITS_GOLDEN_UPDATE=true.
//
// One call in a provider test:
//
//	func TestConsumerPacts(t *testing.T) {
//		srv := httptest.NewServer(handler)
//		defer srv.Close()
//		contracts.Verify(t, contracts.Options{Request: provider.VerifyRequest{
//			ProviderBaseURL: srv.URL,
//			StateHandlers:   states,
//		}})
//	}
//
// With Options.Provider empty, Verify reads contracts.provider (the name the
// consumers pact against) and fetches the published pacts with the qits CLI
// (FetchDeployedPacts) unless QITS_DEPLOYED_PACTS_DIR names them.
//
// The verifier waits Options.Request.RequestTimeout for every request it
// sends, the state set-up (StateHandlers) included, since pact_ffi takes one
// limit; Verify sets DefaultRequestTimeout (60 s, pact-go's own is 10 s) when
// it is zero. A set-up past the limit fails its interaction with a line naming
// the state, the time it took and the limit, instead of only pact-go's "the
// verifier failed to execute"; one past half the limit is logged.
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
// No pact at all skips the test, or fails it when Options.Required is set.
// A declared provider is always required: it has consumers.
//
// # A provider that takes another over route by route
//
// A Go provider that replaces a Java one a few routes at a time answers 501 on
// the routes it does not serve yet. It lists the operations it serves:
//
//   - Options.Operations: only the interactions whose
//     comments.references.qits-call.operationId is listed are verified and
//     reported; the others are counted in the log. An interaction that names
//     no operation fails.
//   - GoldenOptions.Operations: only those operations are replayed; the others
//     are counted in the log. A listed operation that no golden master records
//     fails.
//
// It replays the Java golden masters from their module (GoldenOptions.FS),
// read-only, and its state set-ups hand over the unique tokens they put into
// names (GoldenOptions.State), which freeze as the Java recorder freezes them.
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
// The verifier is handed a copy of the pact that holds that interaction alone,
// since it reads the whole file for every run. So two interactions of one pact
// file with the same description are still verified apart.
//
// # Building
//
// The package links libpact_ffi (pact-go's cgo flags look in /usr/local/lib and
// /opt/pact/lib). The ci-slot image has it. Elsewhere, install it there, or point
// CGO_LDFLAGS (-L<dir>) and LD_LIBRARY_PATH at the directory that holds it.
package contracts
