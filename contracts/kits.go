package contracts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"
)

// The kits: the pacts of the calls the platform's Go libraries make on a
// service's behalf. A service runs them in one test, and Guard holds its use
// of each library to them. Each kit is built from the provider's golden
// masters (qits-3182), as the Java kits are: the service requires the
// provider's golden-masters module (qits.<QITS_DOMAIN>/qits-idp-golden-masters,
// qits.<QITS_DOMAIN>/qits-events-golden-masters) and passes its FS, so the
// states, the params, the requests and the answers are the provider's own
// recordings, and a dependency bump of the module is what moves them.

// IdpCalls are qits-integrations-golib auth's calls to qits-idp. Pass
// auth.PactDiscover, auth.PactJWKS and auth.PactMint.
type IdpCalls struct {
	Discover func(ctx context.Context, client *http.Client, idpURL string) error
	JWKS     func(ctx context.Context, client *http.Client, jwksURL, kid string) error
	Mint     func(ctx context.Context, client *http.Client, tokenURL, clientID, clientSecret string) error
	// The ingress parts' calls (qits-3260). Set them when the service uses
	// auth.Normalizer, auth.DockerRealm or auth.SessionGate: pass
	// auth.PactGrant, auth.PactIntrospectToken and auth.PactIntrospectSession.
	Grant             func(ctx context.Context, client *http.Client, idpURL, authorization string) error
	IntrospectToken   func(ctx context.Context, client *http.Client, idpURL, clientID, clientSecret, token string) error
	IntrospectSession func(ctx context.Context, client *http.Client, idpURL, clientID, clientSecret, cookie string) error
}

// IdpPact is the pact of auth's calls, built from qits-idp's golden masters
// (masters: the FS of qits-idp-golden-masters): the discovery document and the
// signing keys a Validator reads for the first bearer it checks, and the
// client-credentials token every outbound call carries. The issuer is bound by
// value: the Validator checks every bearer's iss against it.
func IdpPact(t *testing.T, masters fs.FS, calls IdpCalls) ConsumerPact {
	t.Helper()
	idp := MustReadGoldenMasters(t, masters, "qits-idp-service")
	const signingKey = "a published signing key"
	rows := []GoldenRow{
		{
			Trigger: OnCall("auth.Validator"), State: signingKey, OperationID: "getOpenIdConfiguration",
			Consumes: []string{"issuer", "jwks_uri"}, Exact: []string{"issuer"},
			Call: func(ctx context.Context, base string, _ Operation) error {
				return calls.Discover(ctx, http.DefaultClient, base+"/idp")
			},
		},
		GoldenRow{
			Trigger: OnCall("auth.Validator"), State: signingKey, OperationID: "getJwks",
			Consumes: []string{"keys[].kty", "keys[].kid", "keys[].use", "keys[].n", "keys[].e"},
			Call: func(ctx context.Context, base string, op Operation) error {
				return calls.JWKS(ctx, http.DefaultClient, base+"/idp/jwks", op.Params["kid"])
			},
		},
		GoldenRow{
			Trigger: OnCall("auth.ClientCredentials"), State: "a service client calling its peers", OperationID: "issueToken",
			RequestHeaders: map[string]string{"Authorization": "{authorization}"},
			Consumes:       []string{"access_token", "expires_in"},
			Call: func(ctx context.Context, base string, op Operation) error {
				id, secret, err := basicCredential(op.Params["authorization"])
				if err != nil {
					return err
				}
				return calls.Mint(ctx, http.DefaultClient, base+"/idp/token", id, secret)
			},
		},
	}
	rows = append(rows, ingressRows(calls)...)
	return idp.Pact(t, consumerName(t), ViaModule(t, "qits-integrations-golib"), rows...)
}

// ingressRows are the calls of auth's ingress parts, for the calls set:
// the grant of a caller's client id and secret (Normalizer, DockerRealm), the
// introspection of a qits_tok_ token with the service's own client
// (Normalizer, DockerRealm) and of a session cookie (SessionGate), each
// accepted and refused. A refusal must reach the probe as an error.
func ingressRows(calls IdpCalls) []GoldenRow {
	var rows []GoldenRow
	refusedOK := func(op Operation, err error) error {
		if op.Status >= 300 {
			if err == nil {
				return fmt.Errorf("contracts: the call passed, and qits-idp answers %d", op.Status)
			}
			return nil
		}
		return err
	}
	if calls.Grant != nil {
		grant := func(variant, state string, consumes []string) GoldenRow {
			return GoldenRow{
				Trigger: OnCall("auth.Normalizer"), State: state, OperationID: "issueToken", Variant: variant,
				RequestHeaders: map[string]string{"Authorization": "{authorization}"},
				Body:           []byte("grant_type=client_credentials"), BodyType: "application/x-www-form-urlencoded",
				Consumes: consumes,
				Call: func(ctx context.Context, base string, op Operation) error {
					return refusedOK(op, calls.Grant(ctx, http.DefaultClient, base+"/idp", op.Params["authorization"]))
				},
			}
		}
		rows = append(rows,
			grant("(a caller's client id and secret)", "a service client calling its peers", []string{"access_token"}),
			grant("(a wrong secret)", "a service client presenting a wrong secret", nil))
	}
	introspect := func(trigger, operation, variant, state, valueParam string, consumes []string,
		call func(ctx context.Context, client *http.Client, idpURL, id, secret, value string) error) GoldenRow {
		return GoldenRow{
			Trigger: OnCall(trigger), State: state, OperationID: operation, Variant: variant,
			RequestHeaders: map[string]string{"Authorization": "{authorization}"},
			Consumes:       consumes,
			Call: func(ctx context.Context, base string, op Operation) error {
				id, secret, err := basicCredential(op.Params["authorization"])
				if err != nil {
					return err
				}
				return refusedOK(op, call(ctx, http.DefaultClient, base+"/idp", id, secret, op.Params[valueParam]))
			},
		}
	}
	if calls.IntrospectToken != nil {
		rows = append(rows,
			introspect("auth.Normalizer", "introspectToken", "(a live token)", "a commissioned token", "token",
				[]string{"accessToken", "expiresIn"}, calls.IntrospectToken),
			introspect("auth.Normalizer", "introspectToken", "(a deleted token)", "a commissioned token that was deleted", "token",
				nil, calls.IntrospectToken))
	}
	if calls.IntrospectSession != nil {
		rows = append(rows,
			introspect("auth.SessionGate", "introspectSession", "(a live session)", "a signed-in person", "sessionToken",
				[]string{"userId", "username", "roles", "expiresAt"}, calls.IntrospectSession),
			introspect("auth.SessionGate", "introspectSession", "(no session)", "no session with the given token", "sessionToken",
				nil, calls.IntrospectSession))
	}
	return rows
}

// basicCredential is the client id and secret of an HTTP Basic authorization.
func basicCredential(authorization string) (string, string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(authorization, "Basic "))
	if err != nil || !strings.HasPrefix(authorization, "Basic ") {
		return "", "", fmt.Errorf("contracts: the state's authorization %q is no HTTP Basic credential", authorization)
	}
	id, secret, ok := strings.Cut(string(raw), ":")
	if !ok {
		return "", "", fmt.Errorf("contracts: the state's authorization holds no client id and secret")
	}
	return id, secret, nil
}

// EventsCalls are qits-eventstream-golib's calls to qits-events. Pass
// eventstream.PactPublish, eventstream.PactEventBody and, for a service that
// listens for events, eventstream.PactNewest, eventstream.PactAfter,
// eventstream.PactPageSize and its durable listeners.
type EventsCalls struct {
	// Publish sends the library's pact event with id to eventsURL; nil when
	// delivered, an error on a refusal.
	Publish func(ctx context.Context, client *http.Client, eventsURL, id string) error
	// Body is the envelope Publish sends, byte for byte.
	Body string
	// Newest reads the newest event with one of names, as a new listener's
	// first catch-up does, and says whether there was one.
	Newest func(ctx context.Context, client *http.Client, eventsURL string, names []string) (bool, error)
	// After reads the first page of events with one of names, as a catch-up
	// does, and returns how many it held and whether it was the last page.
	After func(ctx context.Context, client *http.Client, eventsURL string, names []string) (int, bool, error)
	// PageSize is the limit After sends.
	PageSize int
	// Listeners are the service's durable listeners (eventstream.Listener):
	// each one with names makes catch-up rows.
	Listeners []CatchUpListener
}

// CatchUpListener is what the catch-up rows read from an eventstream.Listener.
type CatchUpListener struct {
	ConsumerID      string
	Names           []string
	ReplayFromEpoch bool
}

// The provider states of qits-events' golden masters the catch-up rows use.
const (
	noEvents         = "no events"
	aFewRecentEvents = "a few recent events"
	listEvents       = "listEvents"
	everyEvent       = "*"
)

// EventsPact is the pact of what qits-eventstream-golib asks qits-events, as
// the Java kit (qits-eventstream-javalib's EventstreamPact) holds it, built
// from qits-events' golden masters (masters: the FS of
// qits-events-golden-masters). The requests are the library's own, as in the
// Java kit: the recording's request is qits-events' fixture, not a promise
// about callers. The states, params, statuses and answers are the recording's.
//
//   - the publish: the idempotent PUT of an event, delivered under a new id
//     and refused under an id that holds other content;
//   - per durable listener that does not replay from the epoch, the read of
//     the newest event it starts at (GET ?limit=1[&name=..]) under "no events";
//   - per durable listener, the first catch-up page
//     (GET ?order=stored&limit=<PageSize>[&name=..]): under "a few recent events"
//     when it takes every event ("*"), else under "no events". Storage order,
//     not occurredAt (qits-3637, as qits-3633 in the Java kit): an outbox
//     stores a late row behind a watermark already past its occurredAt.
//
// A listener with no names makes no row, as the bus reads nothing for it.
// Names are sorted, so the committed file does not depend on the order given;
// qits-events reads the filter as a set.
func EventsPact(t *testing.T, masters fs.FS, calls EventsCalls) ConsumerPact {
	t.Helper()
	events := MustReadGoldenMasters(t, masters, "qits-events-service")
	publish := func(variant, state string) GoldenRow {
		return GoldenRow{
			Trigger: OnCall("eventstream.Bus.Publish"), State: state, OperationID: "publishEvent", Variant: variant,
			Body: []byte(calls.Body), BodyType: "application/json",
			Call: func(ctx context.Context, base string, op Operation) error {
				err := calls.Publish(ctx, http.DefaultClient, base, op.Params["eventId"])
				if op.Status >= 300 {
					if err == nil {
						return fmt.Errorf("contracts: the publish was delivered, and qits-events answers %d in '%s'", op.Status, state)
					}
					return nil
				}
				return err
			},
		}
	}
	rows := []GoldenRow{
		publish("(a new id)", "no event with the given id"),
		publish("(a reused id)", "an event with the given id"),
	}
	catchUp, err := catchUpRows(events, calls)
	if err != nil {
		t.Fatal(err)
	}
	p := events.Pact(t, consumerName(t), ViaModule(t, "qits-eventstream-golib"), append(rows, catchUp...)...)
	p.Listeners = listenerIDs(calls.Listeners)
	if len(calls.Listeners) > 0 {
		p.ListenerNames = map[string][]string{}
		for _, l := range calls.Listeners {
			p.ListenerNames[l.ConsumerID] = listenerNames(append(slices.Clone(p.ListenerNames[l.ConsumerID]), l.Names...))
		}
	}
	return p
}

// catchUpRows are the rows of the durable listeners, in the order given.
func catchUpRows(events *GoldenMasters, calls EventsCalls) ([]GoldenRow, error) {
	if len(calls.Listeners) == 0 {
		return nil, nil
	}
	if calls.Newest == nil || calls.After == nil || calls.PageSize <= 0 {
		return nil, errors.New("contracts: durable listeners need EventsCalls.Newest, After and PageSize (eventstream.PactNewest, PactAfter, PactPageSize)")
	}
	var rows []GoldenRow
	seen := map[string]bool{}
	for _, l := range calls.Listeners {
		if strings.TrimSpace(l.ConsumerID) == "" {
			return nil, fmt.Errorf("contracts: a durable listener has no ConsumerID: %+v", l)
		}
		if seen[l.ConsumerID] {
			return nil, fmt.Errorf("contracts: two durable listeners share ConsumerID %s", l.ConsumerID)
		}
		seen[l.ConsumerID] = true
		names := listenerNames(l.Names)
		if len(names) == 0 {
			continue
		}
		every := names[0] == everyEvent
		variant := "(every name)"
		if !every {
			variant = "(one name)"
			if len(names) > 1 {
				variant = fmt.Sprintf("(%d names)", len(names))
			}
		}
		query := func(pairs ...string) map[string]string {
			q := map[string]string{}
			for i := 0; i < len(pairs); i += 2 {
				q[pairs[i]] = pairs[i+1]
			}
			if !every {
				q["name"] = strings.Join(names, ",")
			}
			return q
		}
		if !l.ReplayFromEpoch {
			rows = append(rows, GoldenRow{
				Trigger: OnSchedule("eventstream.Bus.initialize(" + l.ConsumerID + ")"), State: noEvents,
				OperationID: listEvents, Variant: variant, Query: query("limit", "1"), Consumes: emptyPage,
				Call: func(ctx context.Context, base string, _ Operation) error {
					found, err := calls.Newest(ctx, http.DefaultClient, base, names)
					if err == nil && found {
						err = errors.New("contracts: an empty log has no newest event")
					}
					return err
				},
			})
		}
		state, consumes := noEvents, emptyPage
		if every {
			state, consumes = aFewRecentEvents, recentEventsPage
		}
		want, err := recordedEvents(events, state)
		if err != nil {
			return nil, err
		}
		rows = append(rows, GoldenRow{
			Trigger: OnSchedule("eventstream.Bus.CatchUp(" + l.ConsumerID + ")"), State: state,
			OperationID: listEvents, Variant: variant, Query: query("order", "stored", "limit", fmt.Sprint(calls.PageSize)),
			Consumes: consumes,
			Call: func(ctx context.Context, base string, _ Operation) error {
				n, last, err := calls.After(ctx, http.DefaultClient, base, names)
				if err != nil {
					return err
				}
				if n != want || !last {
					return fmt.Errorf("contracts: the catch-up read %d events (last page: %v), want %d on the last page", n, last, want)
				}
				return nil
			},
		})
	}
	return rows, nil
}

// recordedEvents is how many events qits-events records in state's page.
func recordedEvents(events *GoldenMasters, state string) (int, error) {
	answer, err := events.Answer(state, listEvents)
	if err != nil {
		return 0, err
	}
	page, _ := answer.(*object)
	if page == nil {
		return 0, fmt.Errorf("contracts: qits-events' %s/%s is no page", state, listEvents)
	}
	list, _ := page.vals["events"].([]any)
	return len(list), nil
}

func listenerIDs(ls []CatchUpListener) []string {
	ids := make([]string, 0, len(ls))
	for _, l := range ls {
		ids = append(ids, l.ConsumerID)
	}
	return ids
}

// listenerNames are the names as the rows send them: trimmed and sorted, or
// just "*" when the listener takes every event.
func listenerNames(names []string) []string {
	var keep []string
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == everyEvent {
			return []string{everyEvent}
		}
		if n != "" && !slices.Contains(keep, n) {
			keep = append(keep, n)
		}
	}
	sort.Strings(keep)
	return keep
}

// emptyPage is what a read under "no events" binds: the empty events list.
var emptyPage = []string{"events"}

// recentEventsPage is what the catch-up under "a few recent events" binds:
// every frame field the library reads. environment, originTraceId, onBehalfOf
// and parentId are left out: the recording holds nulls there (a missing or
// null field is "" in a Frame), as the Java kit leaves environment out.
var recentEventsPage = []string{
	"events[].id", "events[].name", "events[].occurredAt", "events[].payload", "events[].description", "events[].publisher",
}

func consumerName(t *testing.T) string {
	t.Helper()
	d, err := ReadDeclaration(RepositoryRoot("."))
	if err != nil {
		t.Fatal(err)
	}
	return d.Repository
}

// CertificatesCalls are qits-integrations-golib's calls to qits-certificates:
// tlscert's fetch of the public certificate (qits-3258, pass tlscert.PactFetch)
// and trust's workload certificate issue (qits-5953, pass trust.PactIssueWorkload).
// Set at least one.
type CertificatesCalls struct {
	Fetch         func(ctx context.Context, client *http.Client, url, authorization, serial string) error
	IssueWorkload func(ctx context.Context, client *http.Client, url, csrPEM string) error
}

// The provider states of qits-certificates' golden masters the certificates kit
// reads: API A1 (getPublicCertificate, with params authorization and serial) and
// workload certificate issuance (issueWorkloadCertificate, qits-5953).
const (
	certificateHeld            = "a public certificate is held"
	certificateCurrent         = "a holder of the current public certificate"
	noCertificateYet           = "no public certificate yet"
	workloadCertificateIssued  = "workload certificate issued"
	workloadCertificateRefused = "workload certificate refused"
)

// CertificatesPact is the pact of qits-integrations-golib's calls to
// qits-certificates, built from qits-certificates' golden masters (masters: the
// FS of qits-certificates-golden-masters):
//   - when Fetch is set, tlscert's fetch of the public certificate with its key
//     (API A1): the certificate answered, 304 to the serial held, and 503 while
//     none is held;
//   - when IssueWorkload is set, trust's workload certificate issue: 201 issued
//     and 403 refused (the golden masters record no Authorization header; the
//     provider injects the state's caller when Authorization is empty).
func CertificatesPact(t *testing.T, masters fs.FS, calls CertificatesCalls) ConsumerPact {
	t.Helper()
	if calls.Fetch == nil && calls.IssueWorkload == nil {
		t.Fatal("contracts: CertificatesPact needs at least one of CertificatesCalls.Fetch or IssueWorkload")
	}
	certificates := MustReadGoldenMasters(t, masters, "qits-certificates-service")
	var rows []GoldenRow
	if calls.Fetch != nil {
		row := func(variant, state string, headers map[string]string, consumes []string, serial func(Operation) string) GoldenRow {
			return GoldenRow{
				Trigger: OnCall("tlscert.Holder"), State: state, OperationID: "getPublicCertificate", Variant: variant,
				RequestHeaders: headers, Consumes: consumes,
				Call: func(ctx context.Context, base string, op Operation) error {
					err := calls.Fetch(ctx, http.DefaultClient, base+op.Example(op.Path), op.Params["authorization"], serial(op))
					if op.Status >= 400 {
						if err == nil {
							return fmt.Errorf("contracts: the fetch passed, and qits-certificates answers %d in '%s'", op.Status, state)
						}
						return nil
					}
					return err
				},
			}
		}
		none := func(Operation) string { return "" }
		auth := map[string]string{"Authorization": "{authorization}"}
		rows = append(rows,
			row("(the certificate)", certificateHeld, auth, []string{"kind", "serial", "certificate", "chain", "key"}, none),
			row("(the serial held)", certificateCurrent,
				map[string]string{"Authorization": "{authorization}", "If-None-Match": `"{serial}"`}, nil,
				func(op Operation) string { return op.Params["serial"] }),
			row("(none yet)", noCertificateYet, auth, nil, none),
		)
	}
	if calls.IssueWorkload != nil {
		workloadRow := func(variant, state string, consumes []string) GoldenRow {
			return GoldenRow{
				Trigger: OnCall("trust.Workload"), State: state, OperationID: "issueWorkloadCertificate", Variant: variant,
				Consumes: consumes,
				Call: func(ctx context.Context, base string, op Operation) error {
					var body struct {
						CSR string `json:"csr"`
					}
					if err := json.Unmarshal(op.Body, &body); err != nil || body.CSR == "" {
						return fmt.Errorf("contracts: golden master %s/%s holds no csr", op.State, op.OperationID)
					}
					err := calls.IssueWorkload(ctx, http.DefaultClient, base+op.Example(op.Path), body.CSR)
					if op.Status >= 400 {
						if err == nil {
							return fmt.Errorf("contracts: the workload issue passed, and qits-certificates answers %d in '%s'", op.Status, state)
						}
						return nil
					}
					return err
				},
			}
		}
		rows = append(rows,
			workloadRow("(issued)", workloadCertificateIssued, []string{"certificate", "chain"}),
			workloadRow("(refused)", workloadCertificateRefused, nil),
		)
	}
	return certificates.Pact(t, consumerName(t), ViaModule(t, "qits-integrations-golib"), rows...)
}

// TogglesCalls are qits-integrations-golib toggles' calls to qits-toggles.
// Pass toggles.PactBool.
type TogglesCalls struct {
	Bool func(ctx context.Context, client *http.Client, baseURL, authorization, slug string) (bool, error)
}

// The provider states of qits-toggles' golden masters the toggles kit reads.
const (
	toggleDeclared   = "toggle %s is declared"
	toggleUndeclared = "a toggle slug is not declared"
)

// TogglesPact is the pact of a service's toggle reads through toggles.Client,
// built from qits-toggles' golden masters (masters: the FS of
// qits-toggles-golden-masters): one row per slug the service reads, under the
// state "toggle <slug> is declared", and one for an undeclared slug, which
// must reach the probe as an error. The pact's path names the slug, which is
// how qits-toggles' retirement run sees that the toggle is still used.
func TogglesPact(t *testing.T, masters fs.FS, calls TogglesCalls, slugs ...string) ConsumerPact {
	t.Helper()
	if len(slugs) == 0 {
		t.Fatal("contracts: TogglesPact needs the slugs the service reads")
	}
	toggles := MustReadGoldenMasters(t, masters, "qits-toggles-service")
	row := func(variant, state string, consumes []string) GoldenRow {
		return GoldenRow{
			Trigger: OnCall("toggles.Client"), State: state, OperationID: "getToggleBoolean", Variant: variant,
			RequestHeaders: map[string]string{"Authorization": "{authorization}"},
			Consumes:       consumes,
			Call: func(ctx context.Context, base string, op Operation) error {
				_, err := calls.Bool(ctx, http.DefaultClient, base, op.Params["authorization"], op.Params["slug"])
				if op.Status >= 300 {
					if err == nil {
						return fmt.Errorf("contracts: the toggle read passed, and qits-toggles answers %d in '%s'", op.Status, state)
					}
					return nil
				}
				return err
			},
		}
	}
	var rows []GoldenRow
	seen := map[string]bool{}
	for _, slug := range slugs {
		if seen[slug] {
			continue
		}
		seen[slug] = true
		rows = append(rows, row("("+slug+")", fmt.Sprintf(toggleDeclared, slug), []string{"$"}))
	}
	rows = append(rows, row("(an undeclared slug)", toggleUndeclared, nil))
	return toggles.Pact(t, consumerName(t), ViaModule(t, "qits-integrations-golib"), rows...)
}
