package contracts

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/pact-foundation/pact-go/v2/consumer"
	"github.com/pact-foundation/pact-go/v2/matchers"
)

// The kits: the pacts of the calls the platform's Go libraries make on a
// service's behalf. A service runs them in one test, and Guard holds its use
// of each library to them. The provider states and their params are the ones
// the providers record in their golden masters (qits-idp, qits-events); the
// Java githost's pacts make the same calls.

// IdpCalls are qits-integrations-golib auth's calls to qits-idp. Pass
// auth.PactDiscover, auth.PactJWKS and auth.PactMint.
type IdpCalls struct {
	Discover func(ctx context.Context, client *http.Client, idpURL string) error
	JWKS     func(ctx context.Context, client *http.Client, jwksURL, kid string) error
	Mint     func(ctx context.Context, client *http.Client, tokenURL, clientID, clientSecret string) error
}

// The provider-state values of qits-idp's golden masters.
const (
	idpKid           = "contract-signing-key"
	idpClientID      = "test-broad"
	idpClientSecret  = "test-broad-secret"
	idpAuthorization = "Basic dGVzdC1icm9hZDp0ZXN0LWJyb2FkLXNlY3JldA=="
)

// IdpPact is the pact of auth's calls: the discovery document and the
// signing keys a Validator reads for the first bearer it checks, and the
// client-credentials token every outbound call carries.
func IdpPact(t *testing.T, calls IdpCalls) ConsumerPact {
	t.Helper()
	signingKey := map[string]any{"kid": idpKid}
	return ConsumerPact{
		Consumer: consumerName(t),
		Provider: "qits-idp-service",
		Via:      ViaModule(t, "qits-integrations-golib"),
		Rows: []Row{
			{
				Trigger: OnCall("auth.Validator"), State: "a published signing key", Params: signingKey,
				OperationID: "getOpenIdConfiguration",
				Exchange: func(i *consumer.V4UnconfiguredInteraction) *consumer.V4InteractionWithResponse {
					return i.WithRequest("GET", "/idp/.well-known/openid-configuration").
						WillRespondWith(200, func(b *consumer.V4ResponseBuilder) {
							b.Header("Content-Type", matchers.Term("application/json", `application/json.*`))
							b.JSONBody(map[string]any{
								"issuer":   matchers.Like("https://idp.qits.localhost"),
								"jwks_uri": matchers.Like("http://dev-qits-idp:8080/idp/jwks"),
							})
						})
				},
				Call: func(ctx context.Context, base string) error {
					return calls.Discover(ctx, http.DefaultClient, base+"/idp")
				},
			},
			{
				Trigger: OnCall("auth.Validator"), State: "a published signing key", Params: signingKey,
				OperationID: "getJwks",
				Exchange: func(i *consumer.V4UnconfiguredInteraction) *consumer.V4InteractionWithResponse {
					return i.WithRequest("GET", "/idp/jwks").
						WillRespondWith(200, func(b *consumer.V4ResponseBuilder) {
							b.Header("Content-Type", matchers.Term("application/json", `application/json.*`))
							b.JSONBody(map[string]any{"keys": matchers.EachLike(map[string]any{
								"kty": matchers.Like("RSA"),
								"kid": matchers.Like(idpKid),
								"use": matchers.Like("sig"),
								"n":   matchers.Like("w22O_ObglnNG60PveaNoDYurV2UhwvgMnL91tE4wBuWFY1yaEujIejjq2Qy-zvOuwYm2QKvHU-KhQ4nXWGJ8I-lXRaCPlmoFYXFXelBMp7abSkerNqBf_Bpc_Zj_cW7r4e69gDkK-3cChOTpsUhXzyuNanKh-h840YqhAPld9lz2Akr4T5hTMlgjjOagWaX_BkIMPmudiMQ8Uv5ppR2pETcAUi2D35L2OwVMBzqjQyykBcIIZgHM9qNUSQmJy-NjdSM4MJfjguxR23Yn4Dpp5HknGbhTOQ-Z90_neU8UVOKhhzDl_tUbpT9Q9ihqJmRmXsIySx2hXECmChLIoOqMlw"),
								"e":   matchers.Like("AQAB"),
							}, 1)})
						})
				},
				Call: func(ctx context.Context, base string) error {
					return calls.JWKS(ctx, http.DefaultClient, base+"/idp/jwks", idpKid)
				},
			},
			{
				Trigger: OnCall("auth.ClientCredentials"), State: "a service client calling its peers",
				Params: map[string]any{
					"audience": "qits-platform", "authorization": idpAuthorization, "callerClientId": idpClientID,
				},
				OperationID: "issueToken",
				Exchange: func(i *consumer.V4UnconfiguredInteraction) *consumer.V4InteractionWithResponse {
					return i.WithRequest("POST", "/idp/token", func(b *consumer.V4RequestBuilder) {
						b.Header("Authorization", matchers.FromProviderState("${authorization}", idpAuthorization))
						b.Body("application/x-www-form-urlencoded", []byte("audience=qits-platform&grant_type=client_credentials"))
					}).WillRespondWith(200, func(b *consumer.V4ResponseBuilder) {
						b.Header("Content-Type", matchers.Term("application/json", `application/json.*`))
						b.JSONBody(map[string]any{
							"access_token": matchers.Like("opaque"),
							"expires_in":   matchers.Integer(3600),
						})
					})
				},
				Call: func(ctx context.Context, base string) error {
					return calls.Mint(ctx, http.DefaultClient, base+"/idp/token", idpClientID, idpClientSecret)
				},
			},
		},
	}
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

const eventID = "00000000-0000-4000-8000-000000000001"

// The provider states of qits-events' golden masters the catch-up rows use.
const (
	noEvents            = "no events"
	aFewRecentEvents    = "a few recent events"
	recordedEvents      = 3 // the events "a few recent events" records
	listEvents          = "listEvents"
	frameIDPattern      = `^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`
	frameInstantPattern = `^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d{1,9})?)?(Z|[+-]\d{2}:?\d{2})$`
	everyEvent          = "*"
)

// EventsPact is the pact of what qits-eventstream-golib asks qits-events, as
// the Java kit (qits-eventstream-javalib's EventstreamPact) holds it:
//
//   - the publish: the idempotent PUT of an event, delivered under a new id
//     and refused under an id that holds other content;
//   - per durable listener that does not replay from the epoch, the read of
//     the newest event it starts at (GET ?limit=1[&name=..]) under "no events";
//   - per durable listener, the first catch-up page
//     (GET ?order=asc&limit=<PageSize>[&name=..]): under "a few recent events"
//     when it takes every event ("*"), else under "no events".
//
// A listener with no names makes no row, as the bus reads nothing for it.
// Names are sorted, so the committed file does not depend on the order given;
// qits-events reads the filter as a set.
func EventsPact(t *testing.T, calls EventsCalls) ConsumerPact {
	t.Helper()
	row := func(variant, state string, status int, delivered bool) Row {
		return Row{
			Trigger: OnCall("eventstream.Bus.Publish"), State: state, Params: map[string]any{"eventId": eventID},
			OperationID: "publishEvent", Variant: variant,
			Exchange: func(i *consumer.V4UnconfiguredInteraction) *consumer.V4InteractionWithResponse {
				return i.WithRequestPathMatcher("PUT", matchers.FromProviderState("/events/api/events/${eventId}", "/events/api/events/"+eventID),
					func(b *consumer.V4RequestBuilder) {
						b.Body("application/json", []byte(calls.Body))
					}).WillRespondWith(status)
			},
			Call: func(ctx context.Context, base string) error {
				err := calls.Publish(ctx, http.DefaultClient, base, eventID)
				if !delivered {
					if err == nil {
						return errors.New("contracts: the publish was delivered, and qits-events refuses an id that holds other content")
					}
					return nil
				}
				return err
			},
		}
	}
	rows := []Row{
		row("(a new id)", "no event with the given id", 201, true),
		row("(a reused id)", "an event with the given id", 400, false),
	}
	catchUp, err := catchUpRows(calls)
	if err != nil {
		t.Fatal(err)
	}
	return ConsumerPact{
		Consumer:  consumerName(t),
		Provider:  "qits-events-service",
		Via:       ViaModule(t, "qits-eventstream-golib"),
		Rows:      append(rows, catchUp...),
		Listeners: listenerIDs(calls.Listeners),
	}
}

// catchUpRows are the rows of the durable listeners, in the order given.
func catchUpRows(calls EventsCalls) ([]Row, error) {
	if len(calls.Listeners) == 0 {
		return nil, nil
	}
	if calls.Newest == nil || calls.After == nil || calls.PageSize <= 0 {
		return nil, errors.New("contracts: durable listeners need EventsCalls.Newest, After and PageSize (eventstream.PactNewest, PactAfter, PactPageSize)")
	}
	var rows []Row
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
		query := func(b *consumer.V4RequestBuilder, pairs ...string) {
			for i := 0; i < len(pairs); i += 2 {
				b.Query(pairs[i], matchers.S(pairs[i+1]))
			}
			if !every {
				b.Query("name", matchers.S(strings.Join(names, ",")))
			}
		}
		if !l.ReplayFromEpoch {
			rows = append(rows, Row{
				Trigger: OnSchedule("eventstream.Bus.initialize(" + l.ConsumerID + ")"), State: noEvents,
				OperationID: listEvents, Variant: variant,
				Exchange: func(i *consumer.V4UnconfiguredInteraction) *consumer.V4InteractionWithResponse {
					return i.WithRequest("GET", "/events/api/events", func(b *consumer.V4RequestBuilder) {
						query(b, "limit", "1")
					}).WillRespondWith(200, emptyPage)
				},
				Call: func(ctx context.Context, base string) error {
					found, err := calls.Newest(ctx, http.DefaultClient, base, names)
					if err == nil && found {
						err = errors.New("contracts: an empty log has no newest event")
					}
					return err
				},
			})
		}
		state, params, answer, want := noEvents, map[string]any(nil), emptyPage, 0
		if every {
			state, params, answer, want = aFewRecentEvents, recentEventsParams, recentEventsPage, recordedEvents
		}
		limit := fmt.Sprint(calls.PageSize)
		rows = append(rows, Row{
			Trigger: OnSchedule("eventstream.Bus.CatchUp(" + l.ConsumerID + ")"), State: state, Params: params,
			OperationID: listEvents, Variant: variant,
			Exchange: func(i *consumer.V4UnconfiguredInteraction) *consumer.V4InteractionWithResponse {
				return i.WithRequest("GET", "/events/api/events", func(b *consumer.V4RequestBuilder) {
					query(b, "order", "asc", "limit", limit)
				}).WillRespondWith(200, answer)
			},
			Call: func(ctx context.Context, base string) error {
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

func jsonHeader(b *consumer.V4ResponseBuilder) {
	b.Header("Content-Type", matchers.Term("application/json", `application/json.*`))
}

// recentEventsParams are the params qits-events records for "a few recent events".
var recentEventsParams = map[string]any{
	"deploymentEventId": "00000000-0000-4000-8000-000000000001",
	"requestEventId":    "00000000-0000-4000-8000-000000000002",
	"ticketEventId":     "00000000-0000-4000-8000-000000000003",
}

// emptyPage is the answer under "no events": an empty last page.
func emptyPage(b *consumer.V4ResponseBuilder) {
	jsonHeader(b)
	b.JSONBody(map[string]any{"events": []any{}})
}

// recentEventsPage is the answer under "a few recent events": every frame
// field the library binds. environment, originTraceId, onBehalfOf and
// parentId are left out: the recording holds nulls there (a missing or null
// field is "" in a Frame), as the Java kit leaves environment out.
func recentEventsPage(b *consumer.V4ResponseBuilder) {
	jsonHeader(b)
	b.JSONBody(map[string]any{"events": matchers.EachLike(map[string]any{
		"id":          matchers.Term("00000000-0000-4000-8000-000000000001", frameIDPattern),
		"name":        matchers.Like("DeploymentActive"),
		"occurredAt":  matchers.Term("2026-01-01T00:00:00Z", frameInstantPattern),
		"payload":     matchers.Like(`{"application":"qits-projects"}`),
		"description": matchers.Like("qits-projects is deployed"),
		"publisher":   matchers.Like("eu.wohlben.qits:qits-deployments-service"),
	}, recordedEvents)})
}

func consumerName(t *testing.T) string {
	t.Helper()
	d, err := ReadDeclaration(RepositoryRoot("."))
	if err != nil {
		t.Fatal(err)
	}
	return d.Repository
}
