package auth

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// TokenPath is where a service serves DockerRealm. Every 401 of a
// Normalizer with Realm set names https://<host>/token.
const TokenPath = "/token"

// DockerRealm is the Distribution spec's token endpoint, as the platform edge
// served it on every host (qits-3260): docker gets a 401 naming the realm,
// GETs it with the credential it stored at `docker login`, and retries with
// the short-lived token it is handed.
//
//   - Basic client id and secret: relayed to <idp>/token as a
//     client_credentials grant; idp's token is handed back.
//   - Basic with a qits_tok_ password (any user): introspected; the JWT it
//     stands for is handed back.
//   - Basic "oauth2:<JWT>": checked offline and handed back as itself.
//
// The answer is {token, access_token, expires_in, issued_at}, never cached.
// No credential: 401 with a Basic challenge only (this endpoint sells
// bearers). idp refused: 401. No verdict from idp (see Normalizer): 502. Route GET and POST
// TokenPath to it, outside the Normalizer, and set Normalizer.Realm.
type DockerRealm struct {
	// Normalizer holds the idp client, the validator and the caches. Required.
	Normalizer *Normalizer
}

func (d *DockerRealm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := d.Normalizer
	n.init()
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	scheme, credential, _ := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	credential = strings.TrimSpace(credential)
	if !strings.EqualFold(scheme, "basic") {
		realmChallenge(w, r, "client credentials required")
		return
	}
	if tok := tokenFromBasic(credential); tok != "" {
		known, err := n.introspectToken(r.Context(), tok)
		switch {
		case err != nil:
			n.log().Log(r.Context(), failureLevel(r.Context(), err, slog.LevelWarn), "the realm could not introspect a token", "error", err)
			dockerError(w, http.StatusBadGateway, "UNAVAILABLE", "the identity provider could not be reached")
		case known.refusal != "":
			dockerError(w, http.StatusUnauthorized, "UNAUTHORIZED", "the identity provider refused this token")
		default:
			issue(w, known.jwt, remaining(known.expires, n.now()))
		}
		return
	}
	if jwt := oauth2Token(credential); jwt != "" {
		_, claims, err := n.checkJWT(r.Context(), jwt)
		switch {
		case IsRefusal(err):
			dockerError(w, http.StatusUnauthorized, "UNAUTHORIZED", "the token is not valid")
		case err != nil:
			n.log().Log(r.Context(), failureLevel(r.Context(), err, slog.LevelWarn), "the realm could not check a JWT", "error", err)
			dockerError(w, http.StatusBadGateway, "UNAVAILABLE", "the identity provider could not be reached")
		default:
			issue(w, jwt, remaining(expiryOf(claims), n.now()))
		}
		return
	}
	if !isClientCredentials(credential) {
		realmChallenge(w, r, "client credentials required")
		return
	}
	issued, expiresIn, err := grantCall(r.Context(), n.idp, n.base(), credential)
	if IsRefusal(err) {
		dockerError(w, http.StatusUnauthorized, "UNAUTHORIZED", "the identity provider refused these credentials")
		return
	}
	if err != nil {
		n.log().Log(r.Context(), failureLevel(r.Context(), err, slog.LevelWarn), "the realm could not check a client with the idp", "error", err)
		dockerError(w, http.StatusBadGateway, "UNAVAILABLE", "the identity provider could not be reached")
		return
	}
	issue(w, issued, expiresIn)
}

func remaining(expiry, now time.Time) int64 {
	return max(0, int64(expiry.Sub(now)/time.Second))
}

// realmChallenge asks for the stored docker login credential: Basic alone,
// as naming Bearer here would point the client back at this endpoint.
func realmChallenge(w http.ResponseWriter, r *http.Request, message string) {
	w.Header().Set("WWW-Authenticate", `Basic realm="`+safeAuthority(r.Host)+`"`)
	dockerError(w, http.StatusUnauthorized, "UNAUTHORIZED", message)
}

// issue writes the Distribution spec's token answer. token is what the docker
// CLI reads, access_token the OAuth 2 name; clients differ, so both.
func issue(w http.ResponseWriter, token string, expiresIn any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"token": token, "access_token": token, "expires_in": expiresIn,
		"issued_at": time.Now().UTC().Format(time.RFC3339Nano),
	})
}
