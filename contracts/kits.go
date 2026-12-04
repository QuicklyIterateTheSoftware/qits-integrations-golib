package contracts

import (
	"context"
	"errors"
	"net/http"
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
// eventstream.PactPublish and eventstream.PactEventBody.
type EventsCalls struct {
	// Publish sends the library's pact event with id to eventsURL; nil when
	// delivered, an error on a refusal.
	Publish func(ctx context.Context, client *http.Client, eventsURL, id string) error
	// Body is the envelope Publish sends, byte for byte.
	Body string
}

const eventID = "00000000-0000-4000-8000-000000000001"

// EventsPact is the pact of the bus's publish: the idempotent PUT of an event,
// delivered under a new id and refused under an id that holds other content.
// A service that also listens for events needs the catch-up reads too, which
// this kit does not hold yet; Guard says so.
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
	return ConsumerPact{
		Consumer: consumerName(t),
		Provider: "qits-events-service",
		Via:      ViaModule(t, "qits-eventstream-golib"),
		Rows: []Row{
			row("(a new id)", "no event with the given id", 201, true),
			row("(a reused id)", "an event with the given id", 400, false),
		},
	}
}

func consumerName(t *testing.T) string {
	t.Helper()
	d, err := ReadDeclaration(RepositoryRoot("."))
	if err != nil {
		t.Fatal(err)
	}
	return d.Repository
}
