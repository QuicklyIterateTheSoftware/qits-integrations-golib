// Package auth gets the service's own bearer and checks the bearers it is
// called with, both against qits-idp.
//
// # Getting a token
//
// ClientCredentials mints an access token with the OAuth client-credentials
// grant for the one platform audience, qits-platform. The deployer provisions
// the service's idp client and injects three variables, which FromEnv reads:
//
//	QITS_RESOURCE_IDP_URL            the idp base, e.g. https://idp.qits.<domain>/idp
//	QITS_RESOURCE_IDP_CLIENT_ID      this service's client id
//	QITS_RESOURCE_IDP_CLIENT_SECRET  its secret
//
// Without QITS_RESOURCE_IDP_URL the idp is https://idp.qits.$QITS_DOMAIN/idp.
// The token is cached and renewed 30 seconds before it expires, because
// resource servers refuse it at exp (qits-2815).
//
// # Checking a token
//
// Validator checks an RS256 JWT against the idp's JWKS: signature, issuer,
// expiry and the qits-platform audience. Roles are the "groups" claim.
// Middleware refuses a request without a valid bearer with 401, and one whose
// roles do not match with 403. qits:system is admitted to every API
// (owner ruling 2026-12-04, qits-3092).
//
// # Reached without the edge
//
// Normalizer, DockerRealm and SessionGate are the platform edge's credential
// checks, for a service that terminates its own TLS (qits-3260): every
// credential form becomes a Bearer JWT, docker gets its token realm, and
// pages get the session gate. See their docs.
package auth

// The platform's roles, as they appear in a token's "groups" claim.
const (
	RoleSystem = "qits:system"
	RoleAdmin  = "qits:admin"
	RoleAgent  = "qits:agent"
)

// Audience is the one audience every platform token carries.
const Audience = "qits-platform"
