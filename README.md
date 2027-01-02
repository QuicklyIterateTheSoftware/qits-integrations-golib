# qits-integrations-golib

Go glue every qits service needs and no service owns. It is the Go side of
qits-integrations-quarkus-javalib: the same platform contracts, in small,
std-lib-first packages.

| Package | What it is | Java counterpart |
| --- | --- | --- |
| `auth` | The service's own bearer (client credentials, audience `qits-platform`, cached, renewed 30 s before exp). Bearer checks against the idp's JWKS, with roles, as HTTP middleware. The edge's credential checks for a service that is reached directly: `Normalizer`, `DockerRealm`, `SessionGate`. | quarkus-oidc-client, qits-auth-core, `qits-ingress-core` |
| `tlsserve` | HTTPS on :443 with a certificate per handshake (`CertSource`; `FileSource` reloads the deployer's PEM files), plain :8080 beside it, 421 for a foreign host, a drain on shutdown. | `qits-ingress-core` (TLS) |
| `publicclaim` | Claims paths on the public host of the service's project at the public ingress (`ServeIngress`), through the internet, and serves them, with release and drain on shutdown. | none (yamux over mTLS on the public port) |
| `downloadkey` | Issues and reads download keys, the key a request to a public host carries on a path not declared `access: open` (qits-5197): `qk1.<kid>.<payload>.<sig>`, Ed25519. | none (qits-5197) |
| `publicgrant` | What a service may publish at the public ingress (qits-5263): the type, its rules, its JSON for the idp and the token, its URI names for the workload certificate. | none (qits-5263) |
| `tlscert` | The platform's public certificate in memory, fetched from qits-certificates and kept current (deadline, events); a `tlsserve.CertSource`. | `qits-certificates-client` |
| `toggles` | Reads a boolean feature toggle from qits-toggles, with the service's bearer and a 5 s cache per slug and call chain. | the hand-rolled toggle clients (qits-maintenance's `GithostGoSwitch`) |
| `cors` | The edge's CORS rules: the platform's private pages with credentials, loopback pages without, preflight before auth. | `qits-ingress-core` (CORS) |
| `httpx` | `traceparent`, `X-Qits-Caller`, `X-Qits-Environment`, `X-Qits-Causation-Id`, `X-Qits-On-Behalf-Of`, `X-Qits-Origin-Trace-Id`: read by server middleware, sent by a client transport that also sends the service's bearer. | qits-http-core, qits-environment-core, eventstream's causation filters |
| `telemetry` | OTLP/HTTP export of traces, metrics and logs to qits-observability, with the bearer. | qits-telemetry-core |
| `trust` | The platform CA bundle (ETag, bearer, CA-only check) as an `x509.CertPool`. An optional workload certificate from a CSR. | qits-trust-core |
| `db` | Patient pgx pool (waits out a postgres restart for up to 14 s), `jdbc:postgresql://` URL parsing, migrations with their own history table. | qits-db-core |
| `health` | `/q/health/live`, `/q/health/ready` and `/q/health`, with pluggable checks. | SmallRye Health |
| `live` | A service's live event stream (qits-5566): a `Hub` that serves the present rows and then each change as server-sent events, scoped for each subscriber, and `Listen`, which reads such a stream from another service. See [live](#live). | none (qits-5566) |
| `ids` | UUIDv7 ids, monotonic within the process. | qits-id-core |
| `refs` | One parser for mentions (`@desk`) and logical ids (`qits-3639`, `qits-ci-service-rr-12`, `qits-i-12`, `idea:<uuid>`), with a registry: a new id kind is one `Register` call. Skips code spans and fenced blocks. | qits-3639 |
| `publishes` | For tests only: which events a piece of a test published, by name. `Recorder` is the event bus's publish observer, with a window (`Start`, `Stop`); the golden-master replay records each request's publishes with it. | qits-eventstream's `PublishObserver`, qits-eventstream-contracts' `PublishedEvents` |
| `pgtest` | For tests only: one embedded Postgres shared by every test process on the machine (or the server `QITS_PGTEST_DSN` names), zonky's binaries through qits-mirror, a database of its own per process and per `Database` call. A test without its database fails; it never skips. | zonky's embedded-postgres in the services' tests |
| `contracts` | For tests only: the contract tooling. Verification of the published consumer pacts, consumer pacts written by tests (with the `auth` and eventstream kits), the call guard, the golden-master replay and the OpenAPI check. | pact-jvm's junit5 provider, qits-pact-consumer, the call-guard tests, the golden-master recorders, OpenApiSchemaExportTest |
| `entitydocs` | For tests only: the entity docs of `@contracts/<application>`, `docs/database/<unit>.md` (Mermaid ER diagrams) and `docs/entities.json` (the entity exposure map), generated from the service's migrations and sqlc models. | `qits database diagram`, qits-arch-rules' EntityExposureTest |
| `actions` | Reads `x-qits-action`, the extension of a service's OpenAPI document that makes an operation a command of the qits CLI. The CLI builds its commands from it; `contracts.CheckOpenAPI` checks it. | none (qits-4466) |
| `openapigen` | A command, not a library: makes a service's HTTP API from `docs/openapi.yml`, so that a service that differs from its document does not compile. See [openapigen](#openapigen). | none (qits-4859) |
| `apicall` | What the code `openapigen` generates runs on: parameters, body, answer, registration. | none (qits-4859) |
| `apidocs` | Serves the committed OpenAPI document at `<prefix>/q/openapi`, YAML or JSON, each with its own ETag: a repeated read answers 304. | SmallRye OpenAPI's `/q/openapi` |
| `docker` | The docker CLI as the system runner drives it: argv builders asserted element for element against the Java driver, their belts, the container spec, a process shell-out with a mandatory deadline and a bounded capture, the GC reads and image keep rules, and the driver calls the runner makes. | qits-containers-javalib (the runner's subset) |
| `workspacefill` | Commands and embedded scripts that hardlink workspaces (`Workspaces`) and single bare release stores (`Releases`) below `/srv/qits/qits-workspaces/node-work` from the node's git mirror (qits-5400, qits-5999, qits-5405). | - |

Build and test: `go vet ./... && go test ./...` with the ci-slot image's Go. A clone of this
repository alone must build. `contracts` links libpact_ffi 0.5.x (see
[contracts](#contracts)).

## Module path

The module path is `qits.<QITS_DOMAIN>/qits-integrations-golib` (owner ruling,
epic qits-3101). The `module` line in `go.mod` is the only place the domain is
written:

- no package imports another package of this module, so no import path holds
  the domain;
- every address is built at run time from `QITS_DOMAIN` (or an explicit
  variable);
- `modulepath_test.go` fails when any other file in the repository contains the
  domain.

A consumer imports `<module path>/auth`, `<module path>/db` and so on.

**When the domain changes** (out of scope today, filed as an idea): run
`go mod edit -module qits.<new domain>/qits-integrations-golib` here and
release. Each consumer then replaces the old path with the new one in its
imports (a `sed` over `*.go`) and in its `require` line (`go mod edit
-droprequire` and `-require`).

## Environment

| Variable | Read by | Default |
| --- | --- | --- |
| `QITS_DOMAIN` | every address below | none |
| `QITS_RESOURCE_IDP_URL`, `_CLIENT_ID`, `_CLIENT_SECRET` | `auth.FromEnv`, `auth.NewValidator` | `https://idp.qits.$QITS_DOMAIN/idp` |
| `QITS_RESOURCE_DB_URL`, `_USERNAME`, `_PASSWORD` | `db.ConfigFromEnv` | none |
| `QITS_TELEMETRY_ENDPOINT` | `telemetry.Setup` | `https://observability.qits.$QITS_DOMAIN/observability/api/otel` |
| `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES` | `telemetry`, `httpx` (caller name) | none |
| `QITS_ENVIRONMENT` | `httpx` (sent as `X-Qits-Environment`) | `platform` |
| `QITS_TRUST_ANCHORS_URL` | `trust.NewAnchors` | `https://certificates.qits.$QITS_DOMAIN/certificates/api/anchors` |
| `QITS_TRUST_ANCHORS` | `trust` pools (a PEM bundle handed to a container) | none |
| `QITS_MAVEN_CENTRAL_URL` | `pgtest` (where the Postgres binaries come from) | `https://mirror.qits.$QITS_DOMAIN/mirror/maven/central` |
| `GOAUTH` (and `NETRC` for its netrc entry) | `pgtest` (the credential for qits-mirror, as go uses it) | `netrc` |
| `QITS_PGTEST_DSN` | `pgtest` (a Postgres to use instead of starting one: a superuser or `CREATEDB` `postgres://` URL) | none: the shared embedded server |
| `QITS_DEPLOYED_PACTS_DIR` | `contracts.Verify` (pacts of every deployed consumer version, set by the release gate) | none |
| `QITS_TLS_CERT_FILE`, `QITS_TLS_KEY_FILE` | `tlsserve.FileSourceFromEnv` (set by the deployer for `tls: wildcard`) | none: no TLS listener |
| `QITS_SERVED_HOSTS` | `tlsserve.Serve` (421 for other hosts), `tlscert` (which new certificates to take) | none: no host check; every certificate |
| `QITS_TLS_CERT_FILE`, `QITS_TLS_KEY_FILE` (again), `QITS_RESOURCE_CERTIFICATE_SERIAL` | `tlscert.New` (the certificate the deployer handed over) | none: a placeholder until the first fetch |
| `QITS_DOMAIN` (again) | `tlscert.DefaultURL` | `https://certificates.qits.$QITS_DOMAIN/certificates/api/public-certificate`; neither set is an error |
| `QITS_WORKLOAD_CERTIFICATE_URL` | `trust.WorkloadURL` | `https://certificates.qits.$QITS_DOMAIN/certificates/api/workload-certificates` |
| `QITS_PUBLIC_ENDPOINT_HOST`, `QITS_PUBLIC_ENDPOINT_PORT` | `publicclaim.ServeIngress` (set by the deployer for a service with an https endpoint) | none: no registration at the public ingress |
| `QITS_PUBLIC_SESSION_HOST` | `publicclaim.ServeIngress` (optional: a name with the IPv4 addresses of the ingresses) | none: one session, dialled by `QITS_PUBLIC_ENDPOINT_HOST` |
| `QITS_TOGGLES_URL` | `toggles.New` (an origin, no path) | `https://toggles.qits.$QITS_DOMAIN`; neither set is an error |

## A service, start to finish

```go
tokens, err := auth.FromEnv()                 // the service's own bearer
shutdown, err := telemetry.Setup(ctx, telemetry.Options{Tokens: tokens})
defer shutdown(context.Background())

pool, err := db.OpenFromEnv(ctx)              // waits while postgres starts
_, err = db.Migrate(ctx, pool, migrationsFS, db.MigrateOptions{})

var probes health.Registry
probes.AddReadiness("database", pool.Ping)

mux := http.NewServeMux()
probes.Register(mux)
validator := auth.NewValidator()
mux.Handle("GET /api/things", validator.Middleware(auth.RoleAdmin)(thingsHandler))

client := httpx.NewClient(tokens)             // headers + bearer on every call
http.ListenAndServe(":8080", httpx.Middleware(mux))
```

In a handler, call other services with `client` and the request's context;
the trace, the caller, the causation id and the chain headers go with it.

## auth

- `ClientCredentials.Token(ctx)` returns a cached token and mints a new one 30 s
  before its JWT `exp`. `Invalidate()` drops it after a 401. Client id and
  secret go form-encoded in HTTP Basic, as qits-idp reads them.
- `Validator` reads `issuer` and `jwks_uri` from
  `<idp>/.well-known/openid-configuration`, accepts RS256 only, checks the
  issuer, the `qits-platform` audience and `exp` (30 s leeway), and refetches
  the keys (at most every 30 s) when a token names an unknown `kid`.
- `Middleware(roles...)`: 401 without a valid bearer, 403 when none of the
  roles is in the `groups` claim, 503 when the idp cannot be reached.
  `qits:system` is admitted to every API (owner ruling, qits-3092). The claims
  are on the context: `auth.ClaimsFrom(ctx)`. `Claims.ServiceProject` is the slug of the project the
  calling service belongs to; it is empty for every other caller (qits-5401).

### Reached without the edge (qits-3260)

When a service terminates its own TLS (`tls: wildcard`, then `ingress: direct`
in its `deployments.yml`), nothing in front of it checks callers any more.
These parts do what the edge did, with the same rules (ported from qits-edge's
`EdgeAuth`, `EdgeSessions` and `EdgeWebSocketBearer`):

- `Normalizer.Middleware` accepts every credential a platform client sends and
  hands the handler `Authorization: Bearer <JWT>`:
  - Bearer JWT, and git's Basic `oauth2:<JWT>`: checked offline.
  - Bearer `qits_tok_…`, or Basic with a `qits_tok_…` password: introspected at
    `<idp>/api/tokens/introspect` with the service's own idp client; idp's
    answer, a refusal too, is cached 15 s.
  - Basic client id and secret (maven, npm, git): a `client_credentials` grant
    at `<idp>/token`; an acceptance is cached up to 300 s by a SHA-256 of the
    credential, a refusal is not cached.
  - Only audience `qits-platform`. A refusal is 401 with a Bearer and a Basic
    challenge; no verdict from idp is 503 with `Retry-After: 1`, never 401
    (git's credential helper erases a credential on 401), and never cached.
    idp's answers are read like this (`DockerRealm` too, with 502 for 503):

    | idp answers | the caller gets |
    |---|---|
    | `invalid_client` (401 or 400) to a client id and secret | 401 |
    | 404 with `{"error":"not_found"}` to a token | 401, cached 15 s |
    | nothing (network, timeout) | repeated for `RetryWindow` (45 s), then 503 |
    | 5xx or 429 | repeated for 4 s at most (five calls; a `Retry-After` in seconds is honoured, one beyond the 4 s ends it at once), then 503 |
    | 401 or 403 to a token: this service's own client is refused | 503 at once, logged as an error |
    | anything else, such as a 404 without that body or a 200 without a token | 503 at once |

    A fake idp in a test must therefore answer an unknown token with idp's own
    404 and body; a bare 404 or 401 is a 503.
  - No credential: 401, except on `HealthPaths` (exact match),
    `AnonymousPaths` (prefixes) and pages a `SessionGate` admitted. Nothing is
    anonymous by default. A path with an encoded character (`%2F`), an empty,
    `.` or `..` segment, or a trailing slash is never anonymous. A credential
    that is presented is always checked.
  - A browser WebSocket's `['qits.bearer', <token>]` subprotocol offer moves
    into `Authorization` (403 from a page that is neither on the loopback,
    a private platform page, nor — when
    `AllowPrivateSubdomainsWebSocketBearer` is set — a private sibling project
    subdomain, see `cors`).
  - Every inbound `X-Qits-*` header is removed unless the caller presented a
    JWT bearer with `qits:system`.
- `DockerRealm` serves the docker token endpoint (`GET|POST /token`): Basic
  in, `{token, access_token, expires_in, issued_at}` out. Set
  `Normalizer.Realm`, so a 401 names `https://<host>/token`.
- `SessionGate.Middleware`, for routes that serve pages: the `qits-session`
  cookie (the configured `CookieName`), read from the raw `Cookie` lines by
  one strict reader: when the name appears more than once, in any spelling a
  lenient reader also accepts (after `,` or whitespace, another case, a second
  `Cookie` line), the request has no session, because a host under the domain
  can plant a second cookie that browsers send first. A request whose `Host`
  or `X-Forwarded-Host` is a public host (see `httpx`; `publicclaim` sets
  `public.qits.<domain>`) has no session, whatever cookie it carries, so a
  configured `CookieName` needs no entry in `publicclaim`'s `PlatformCookies`
  for the gate's sake. It is introspected at `<idp>/api/sessions/introspect` with the service's
  own client (cached 30 s, 60 s more while idp does not answer at all; an error answer keeps no session), is a gate only. With no
  session a navigation gets 302 to `https://idp.qits.<domain>/idp/login?return_host=…&return_path=…`,
  anything else 401. A WebSocket upgrade, or a method other than GET, HEAD and
  OPTIONS, that relies on the cookie alone gets 403 unless its `Origin`
  (without one, on a navigation, its `Referer`) is a private platform page
  (see `cors`); a loopback page never counts for the cookie. The return host
  is never a public host; such a name falls back to `qits.<domain>`. A 401
  never names a public host as a realm. The calls to idp (`Normalizer`,
  `SessionGate`, `ClientCredentials`) go to no public host, not even after a
  redirect: they carry a client secret, a session cookie or a token.

The service's own `Validator.Middleware(roles…)` stays as it is behind them.
`Normalizer` without a `Validator`, and `SessionGate` without the service's idp
client or the domain, panic when wired: there is no open mode (owner ruling).
Their idp calls are in `contracts.IdpPact` (set `IdpCalls.Grant`,
`IntrospectToken`, `IntrospectSession`); `contracts.Guard` asks for them.

## tlsserve

`Serve(ctx, handler, Options)` runs the service's listeners (qits-3260):

- **TLS on `:443`** when `Options.Source` is set. The certificate comes from
  `Source.GetCertificate` on every handshake, so a new one is served without a
  restart. HTTP/2 is offered. A request whose Host is not one of
  `Options.Hosts` (default `QITS_SERVED_HOSTS`) gets 421, so a coalesced
  HTTP/2 connection never reaches the wrong service.
- **Plain HTTP on `:8080`.** With `Ingress: "edge"` (the default) it serves
  everything, because the edge still proxies there, also for a while after
  the service set `ingress: direct`. With `Ingress: "direct"` it answers only
  `Options.HealthPaths`, on an exact match of a clean path (none by default).
- **Shutdown:** keep-alive off and still serving for 5 s, so pooled clients
  move to the next task, then a drain of at most 20 s.

`FileSourceFromEnv()` reads `QITS_TLS_CERT_FILE` and `QITS_TLS_KEY_FILE`
(full chain and key, PEM), which the deployer sets for `tls: wildcard`, and
reloads them when either file changes (checked every minute; a swapped symlink
counts). It returns nil when neither is set. A source with a `Run(ctx)` method
(`*tlsserve.Files`, `*tlscert.Holder`) is run by `Serve`.

Port 443 as user 1001 works because Docker 20.10 and later sets
`net.ipv4.ip_unprivileged_port_start=0` in containers.

## tlscert

The public certificate from qits-certificates, held in memory (qits-3258).
`*tlscert.Holder` is a `tlsserve.CertSource`.

```go
anchors := trust.NewAnchors("", tokens)
go anchors.Run(ctx, 0, 0)
holder, err := tlscert.New(tlscert.Options{Tokens: tokens, Anchors: anchors})
probes.AddReadiness("public-certificate", func(context.Context) error {
	if !holder.Ready() {
		return errors.New("no public certificate yet")
	}
	return nil
})
err = tlsserve.Serve(ctx, h, tlsserve.Options{Source: holder}) // runs holder.Run
```

- **Boot:** the files the deployer hands over (`QITS_TLS_CERT_FILE`,
  `QITS_TLS_KEY_FILE`: `/run/secrets/qits-tls.crt|key`), then a fetch with
  backoff (1 s doubling to 30 s).
- **Refusal:** when either variable is set, `New` fails unless both files
  read and form a valid, unexpired pair. The error names the variable and the
  path. There is no fallback, so the service needs no file check of its own:
  return the error from `main`.
- **Placeholder:** only with no file named and `Options.StartWithoutFiles`
  set (a service the deployer hands no files). It is self-signed, `Ready()` is
  false, and the first fetch replaces it. With no file named and without the
  option, `New` fails.
- **Fetch:** API A1, `GET https://certificates.qits.$QITS_DOMAIN/certificates/api/public-certificate`
  (qits-certificates' one TLS port, by its host name; qits-3607) with the
  service's bearer (a `qits:system` token of its application principal) and
  `If-None-Match: "<serial>"`, over TLS checked against the system roots and
  the platform anchors: the port serves the public certificate once one
  exists, and a platform-CA one for the same name before. A certificate that ends before the held one is not taken.
- **Where:** the address is this library's concern, and a service sets none.
  `Options.URL`, else `QITS_CERTIFICATES_CLIENT_URL`, else the default above.
  The bearer goes only to https under `qits.$QITS_DOMAIN` (the default's
  origin among them), `https://nodes.$QITS_DOMAIN`, `Options.AllowedHosts` and
  `QITS_CERTIFICATES_CLIENT_ALLOWED_HOSTS` (comma-separated). A test points the
  holder at a fake with these two variables and `QITS_TRUST_ANCHORS`; a URL
  that is not allowed fails before a bearer is minted.
- **When:** at start, at `notAfter − 7 days` (hourly after that until a newer
  one exists), and when `HandleEvent` asks:
  - `CertificateIssued`: when the SAN rule below may hold for its names.
  - `CertificateExpiring`: when it names the held serial and a newer one exists.
- **What is taken (the SAN rule):** a fetched certificate replaces the held one
  only when nothing usable is held, the held one is the temporary one
  (platform CA) and the new one is public or ends later, the held one ends
  within 7 days, or a name in `QITS_SERVED_HOSTS` is not covered by the held
  one and is by the new one (one-label wildcards). Without served names every
  newer certificate is taken. Anything else is ignored; so is a certificate
  that ends earlier, or a temporary one while a public one is held.
- **Acknowledgement:** after a swap, `Run` asks once more with the new serial.
  qits-certificates counts that 304 as taken and stops its
  `CertificateExpiring` warnings for this service.
- The package imports no eventstream. Wire it into your own listener:

  ```go
  eventstream.Listener{ConsumerID: "<service>-certificates",
  	Names: []string{"CertificateIssued", "CertificateExpiring"},
  	Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
  		return holder.HandleEvent(f.Name, []byte(f.Payload))
  	}}
  ```

  A service without eventstream relies on the deadline.
- The swap is an atomic pointer: the next handshake gets the new certificate.
- **Adopt it** with these lines. `.config/qits/deployments.yml`:

  ```yaml
  tls: wildcard              # the deployer hands over the files and the served names
  certificate_reload: memory # the default; the holder swaps, so no redeploy per certificate
  ```

  `main.go`, where the service builds its TLS listener (`tokens` is its
  `auth.ClientCredentials`):

  ```go
  holder, err := tlscert.New(tlscert.Options{Tokens: tokens})
  if err != nil {
  	return err // the declared files do not work: do not start
  }
  ```

  plus the readiness check and the listener above, `contracts.CertificatesPact`
  in `ownPacts` and `qits-certificates-service: { packages: [maven] }` under
  `contracts.pacts` in `.config/qits/release.yml`. Call `New` only when the
  deployer named the files (or with `StartWithoutFiles`); with neither it
  fails. No URL, no file check, and no package variable for tests.
- Pact: `contracts.CertificatesPact(t, certificatesgm.FS,
  contracts.CertificatesCalls{Fetch: tlscert.PactFetch})`; `Guard` asks for it
  when the code uses `tlscert.New`. It needs qits-certificates' golden masters
  with the states `a public certificate is held` (200), `a holder of the
  current public certificate` (304) and `no public certificate yet` (503) of
  `getPublicCertificate`, with params `authorization` and `serial`.

## toggles

Reads a declared boolean toggle from qits-toggles:
`GET /toggles/api/toggle/{slug}/boolean`, which answers `true` or `false`.

```go
flags, err := toggles.New(toggles.Options{
	Tokens:     tokens,                                     // the service's own bearer
	HTTP:       httpx.NewClient(nil),                       // traceparent, X-Qits-On-Behalf-Of, …
	OnBehalfOf: func(ctx context.Context) string { return httpx.From(ctx).OnBehalfOf },
})
on, err := flags.Bool(ctx, "workspaces-go")             // an error when qits-toggles cannot answer
on := flags.BoolOr(ctx, "workspaces-go", false)          // the fallback, with a warning
```

- **The address** is `QITS_TOGGLES_URL`, else
  `https://toggles.qits.$QITS_DOMAIN`. With neither, `New` fails. The bearer
  goes only where `BearerAllowed` admits; another address fails in `New`.
- **Errors are not values.** `Bool` returns an error when qits-toggles cannot
  be reached, times out (2 s, `Timeout`), refuses, or declares no such slug
  (`ErrUndeclared`, its 400). `BoolOr` takes the fallback from the caller and
  logs a warning, at most once a minute. A 401 drops the token
  (`Invalidate()`) and tries once more.
- **The chain.** qits-toggles freezes the first answer per origin trace id, so
  every hop of a call chain sees the same value. Pass `httpx.NewClient(nil)`:
  it sends `traceparent`, `X-Qits-Origin-Trace-Id` and `X-Qits-On-Behalf-Of`,
  so a chain a Java service started under another origin keeps that origin
  through a Go hop (qits-3405).
- **The cache** keeps an answer for `CacheFor` (5 s; negative: no cache) under
  (slug, trace id, on-behalf-of). Not under the slug alone: two chains may get
  different answers (a USER rule, a freeze made before a rule change), and one
  chain must not get another chain's answer. The subject is `OnBehalfOf(ctx)`,
  and the client sends it as `X-Qits-On-Behalf-Of` itself, so the key and the
  request agree. With neither a trace id nor a subject, nothing is kept.
  Errors are not kept.
- **Pact**: `contracts.TogglesPact(t, togglesgm.FS,
  contracts.TogglesCalls{Bool: toggles.PactBool}, "<slug>", …)`, one row per
  slug the service reads; `Guard` asks for it when the code uses
  `toggles.New`. The pact's path names the slug, which is how qits-toggles'
  retirement run sees that a toggle is still used. It needs qits-toggles'
  golden masters as a Go module, `qits.<QITS_DOMAIN>/qits-toggles-golden-masters`,
  with the states `toggle <slug> is declared` and `a toggle slug is not
  declared` of `getToggleBoolean`.

## publicclaim

Serves paths on the public host of the service's project at the public ingress
(`public-ingress-goservice`, qits-4985, qits-5007; contracts C3 and C5). The
service dials the public ingress at its public name, through the internet,
like any outside client. Nothing dials the service, and the public ingress
shares no network with it.

1. Declare the `https` paths in the repository's `.config/qits/endpoints.yml`
   (a claim is all or nothing, and a path counts only once a person has
   approved it).
2. Run `publicclaim.ServeIngress` beside the service's own server, with the
   workload certificate:

   ```go
   workload := &trust.Workload{...} // the service's workload certificate
   go workload.Run(ctx)
   go func() {
   	err := publicclaim.ServeIngress(ctx, publicclaim.Options{
   		Prefixes: []string{"/myapp/public"}, Handler: publicHandler,
   		Workload: workload, Version: version,
   	})
   	...
   }()
   ```

- Host and port come from the deployer: `QITS_PUBLIC_ENDPOINT_HOST` and
  `QITS_PUBLIC_ENDPOINT_PORT`. Without both, `ServeIngress` logs one line and
  returns nil. With only one it returns an error. The connection leaves the
  service's network directly, as any outbound call does; not through
  qits-egress, which would end the TLS that carries the client certificate.
- `QITS_PUBLIC_SESSION_HOST` (optional) names the IPv4 addresses of the
  ingresses. While the public ingress moves to another node, two of them serve,
  and each routes only to the services registered at it. `ServeIngress` looks
  the name up at its start and every 30 s and keeps one session at each
  address, two at most, on the port of `QITS_PUBLIC_ENDPOINT_PORT`:
  - Without the variable, or with `Options.Address` set, there is one session,
    dialled by the public host name, and no lookup. A value that is not a host
    name is logged as one WARN and then ignored.
  - While the name has never resolved, there is one session by the public host
    name. When it resolves, that session is kept if it is at one of the
    addresses.
  - When a later lookup fails, the last addresses stay. Only when no session
    holds a claim is the public host name dialled again.
  - An address that is gone is not dialled again; its session serves until that
    ingress ends it, which is logged at INFO. If the address comes back, that
    session is used again.
  - Of more than two addresses, those in use are kept, then the lowest are
    taken, with one WARN.
  - `Options.Resolver` replaces `net.DefaultResolver` for these lookups, for
    example in a test.
- A session is TLS 1.3 on the public port with ALPN `public-ingress/1`. The
  server is checked as any public site (the system roots, or `Roots`; name
  `QITS_PUBLIC_ENDPOINT_HOST` or `Options.ServerName` at every address, never
  the session host). The client certificate is the workload
  certificate: it proves the application without handing the ingress a
  bearer. Then yamux with the service as the client. The first stream is the
  JSON-lines control stream (`claim`, `release`; `claimed`, `refused`,
  `goaway`); every stream the ingress opens is one request for `Handler`.
- The claim carries `instance`, the task's host name, so the ingress logs a
  hand-over between tasks apart from a second session of one task. The ingress
  accepts only a certificate shaped like a workload certificate (at most
  24 h 10 min, signed by an anchor itself), so use `trust.Workload`.
- `Handler` sees the host and port the client named, in `Host` and
  `X-Forwarded-Host`. Build a redirect or a download URL on the own host from
  one of them: the ingress drops a redirect to another port, and installed
  clients refuse a download from another host than the one they asked.
- The ingress may be hostile, so only a closed list passes:
  `<project>.public.<domain>`, in lower case, with no port, `:443` (left out
  for `Handler`) or `:8443`. For any other `Host`, `Handler` sees the host and
  port of the deployer. `X-Forwarded-Host` from the ingress is never read;
  `X-Forwarded-Port` and `Forwarded` are dropped. If you set `PublicHost`,
  `Handler` sees that for every request.
- One session per address at a time. On `goaway` (the ingress task stops) a new
  session is dialled at the same address after the backoff, and the routing mesh
  sends it to the task that replaces it; the old session serves until the
  ingress ends it. At most two sessions live at one address (`MaxSessions`),
  and four over all; `MaxStreams` counts over all of them.
- Every dial waits the backoff: 0.5 s doubling to 30 s, after a lost
  session, a refused claim and a `goaway` alike. It starts again from 0.5 s
  only after a session that lasted 30 s, so a host that answers every claim
  with `goaway` cannot make the client spin. Failed claims log INFO once and
  escalate to WARN once after 90 s (per address when using a session host; the
  90 s go on if an address leaves and comes back within 10 minutes, without
  counting the time away).
- A refused claim closes the session and is tried again with backoff, so a
  prefix the next deploy declares is taken without a restart.
- On ctx end all sessions at the same time send `release`, keep accepting for
  `ReleaseGrace` (1 s), let running requests finish (`DrainTimeout`, 20 s), and
  only then close; `ServeIngress` returns after that. Give the task a stop
  grace period longer than both.
- No bearer goes to the ingress. `trust.Workload` sends its bearer only to
  qits-certificates.

**End-to-end test.** `e2e_test.go` runs this client against the real
`public-ingress-goservice`, built from a checkout. It has the build tag `e2e`,
because this repository alone cannot build it, so CI does not run it:

    QITS_E2E_INGRESS=<public-ingress-goservice> \
      go test -tags e2e -run E2E ./publicclaim

It replaces only the check of the server's egress lock, which needs a container.

### An issuer of download keys

A service whose `endpoints.yml` says `issuer: true` signs download keys
([downloadkey](#downloadkey)), and tells the public ingress how to check them, over its sessions:

```go
iss := &publicclaim.Issuer{PublicKeys: []ed25519.PublicKey{current}, Ended: endedFromTheDatabase}
go func() { errs <- publicclaim.ServeIngress(ctx, publicclaim.Options{..., Issuer: iss}) }()
...
iss.End(downloadkey.IDText(id), expiry) // a token redeemed or revoked
```

- On each session, after the granted claim: the whole ended backlog first (`Ended`, every key id
  whose until is still ahead, in `ended` lines of at most 256, possibly none), then `issuer-keys`
  last, so a restarted entry knows every ended key before a key of the issuer verifies (desk ruling
  2026-12-25). Then each `End` as it comes, to every open session, so a used key is refused at both
  ingresses. They hear of it some milliseconds apart, and an ingress whose session is broken hears
  of it only with the backlog of its next session: until then it still accepts the key. So a
  download key must not be the only protection. `Ended` may be called for two sessions at once.
- While `Ended` fails, the session tries again with backoff (0.5 s to 30 s) and `issuer-keys`
  waits. `End` never blocks; a session with more than 4096 waiting reads the backlog again.
- `PublicKeys` holds 1 to 4 keys: the current one, and the one before it while keys it signed live.
  Entries left out of a line: an until that has passed (one with fractions is rounded up), an id
  that is not 22 base64url characters of 16 bytes. The lines are the entries' bounds
  (`MaxIssuerKeys`, `MaxEndedPerLine`); a line past them is a strike there.
- Without `Issuer` nothing changes. The signing key never goes into `Options`: keep it in the
  issuer's own database, out of logs, recordings and answers.

### What reaches `Handler`

qits-public sees public traffic in plain text, so the client treats it as
hostile: it may open any number of streams and send any bytes on them. The
client parses each request itself and checks it before `Handler` sees it:

- **Only claimed prefixes.** `Handler` receives only requests whose path lies
  inside one of `Prefixes`, on a segment boundary (`/a/b` covers `/a/b` and
  `/a/b/...`, not `/a/bc`), as qits-public matches. Everything else answers
  404 in the client. Still give `Handler` only the public routes, never the
  service's whole mux.
- **400 before matching** for: `.` or `..` segments (also `%2e`), empty
  segments, a `%` left after decoding (double encoding such as `%252e`),
  bytes that are not valid UTF-8 (overlong forms such as `%c0%ae`), `;` (also `%3b`), encoded `/` or `\` (`%2f`, `%5c`), a raw `\`,
  control bytes, a target that is not a path (absolute URL, `*`, authority),
  `CONNECT`, an `Upgrade` header or `Connection: upgrade` (no WebSocket, no
  h2c), any protocol but HTTP/1.x. Prefixes in `Options` follow qits-public's
  grammar `/seg(/seg)*`, each segment `[a-z0-9][a-z0-9._-]*`.
- **One request per stream.** No keep-alive: the client answers one request
  with `Connection: close` and reads nothing after it.
- **Headers: an allowlist.** Only these request headers from qits-public
  reach `Handler`: `Accept`, `Accept-Charset`, `Accept-Encoding`,
  `Accept-Language`, `Cache-Control`, `Pragma`,
  `Content-Type`, `Content-Length`, `Content-Language`,
  `Cookie`, `User-Agent`, `Origin`, `Referer`, `If-Match`, `If-None-Match`,
  `If-Modified-Since`, `If-Unmodified-Since`, `If-Range`, `Range`, `DNT`,
  `Upgrade-Insecure-Requests`, `Sec-Fetch-Dest`, `-Mode`, `-Site`, `-User`,
  and `Sec-CH-*`. Every other header is dropped: `Forwarded`,
  `X-Forwarded-*`, every `X-Qits-*`, hop-by-hop headers, `X-Real-IP`, `Via`,
  `X-Original-URL`, `X-HTTP-Method-Override`, `traceparent` (a public caller
  does not join the platform's traces), and every name with `_`. To let one
  more header through, name it in `ExtraHeaders`, exactly; a wildcard, a
  name with `_`, `X-Qits-*`, `X-Forwarded-*`, `Forwarded`, `Host`,
  `Authorization` or a hop-by-hop name refuses to start.
- **Anonymous, always.** `Authorization` never reaches `Handler`, and the
  platform's own cookies (`qits-session`, `qits-device`, `__Host-qits-device`, names matched
  without case) never pass, nor any name in `PlatformCookies`: a service
  whose `auth.SessionGate` sets `CookieName` must name it there, or
  `Handler` receives the session cookie the gate trusts. `Cookie` is written anew, not filtered: it is
  parsed strictly: pairs split by `;` and at most one space; a name is
  `[A-Za-z0-9_-]{1,64}` exactly (no `%`, `.`, space or other token
  characters, which some readers decode or turn into `_`); a value is at most
  4096 cookie-octets, optionally quoted, never decoded. Only the pairs that
  parse and are not the platform's (compared without case, `_` read as `-`)
  are written back, as `name=value; name=value`. A comma outside a quoted value, more than 50
  pairs or more than 8 KiB yields no cookies at all. So no
  platform credential can authenticate a public request, whatever the
  public caller or qits-public sends: put no `SessionGate` or `Normalizer`
  in front of `Handler` expecting to find a user there. Then the client sets `Host` and
  `X-Forwarded-Host` to `PublicHost` (default `ServerName`, the public
  name; with `ServeIngress` the host the client named, if it is on the list
  [above](#the-public-ingress)), `X-Forwarded-Proto: https`, and `X-Qits-Public-Prefix` to the
  claimed prefix the path matched. `X-Qits-Public-Prefix` is on every public
  request and qits-public cannot forge it: it marks a request from the
  public internet.
- **No compressed bodies.** A request with any `Content-Encoding` but
  `identity` answers 415, and the header never reaches `Handler`: the body
  bound counts the bytes `Handler` reads, and a compressed body would grow
  past it in a server that decompresses.
- **No trailers.** A request with a `Trailer` header answers 400; trailers
  sent without one never reach `Handler` (`r.Trailer` stays empty).
- **Bounds.** `0` means the default; a negative value refuses to start, so no
  bound can be turned off.

  | Option | Default | Over the bound |
  | --- | --- | --- |
  | `MaxHeaderBytes` | 16 KiB (net/http adds 4 KiB slack) | 431 |
  | `MaxBodyBytes` | 10 MiB | 413, or a read error in `Handler` for a chunked body |
  | `HeaderTimeout` | 10 s for the request line and headers | stream closed |
  | `BodyTimeout` | 60 s for the body, after the headers | read error |
  | `IdleTimeout` | 60 s with no byte moving either way | stream closed |
  | `WriteTimeout` | 60 s for one write that makes no progress (each write that moves bytes starts it again); also each write to qits-public on the session | stream closed; on the session: session ended |
  | `MaxRequestDuration` | 5 min from the stream's start, the answer included (qits-public's `QITS_PUBLIC_MAX_REQUEST_DURATION` default) | stream closed |
  | `MaxStreams` | 64 streams at a time, over every session | stream reset at once (qits-public answers 502), WARN |

  The body deadline starts when the headers are read, so it also bounds a
  body nobody reads after a 400 or 404. So the longest answer is 5 minutes,
  and it must move a byte at least every 60 s: an event stream sends a
  comment line (`:\n\n`) more often than that. Upgrades are refused
  (400), so a WebSocket cannot pass the client. The stream cap holds for the whole
  client, across every session. Nothing waits for a slot: a burst over the
  cap delays no other stream. There is no rate cap in the client: one
  shared by all users would let one anonymous client get everyone's
  streams refused. qits-public limits each address.
- **The session.** `LimitSession` reads the yamux frame headers both ways.
  A limit that one stream can reach acts on that stream, never on the
  session: an anonymous client can make qits-public send any request, and
  must not cut the other users of the service.
  - *Admission:* a stream qits-public opens is admitted only with a free
    slot of `MaxStreams`, and while fewer than `MaxStreams + 48` streams
    are open. Otherwise it is reset at once: its frames never reach yamux,
    so it holds no bytes and starts no goroutine. The slot comes back
    exactly once: when the stream has ended both ways and its handler has
    returned. A closed session gives back only the slots of streams no
    handler took; a handler still running keeps its slot, so ending
    sessions cannot let more than `MaxStreams` handlers run at once.
  - *Own allowance:* each admitted stream and the control stream hold at
    most their window of 256 KiB (yamux's fixed window).
  - *Resets:* at most 256 wait to be written, one per stream; past that a
    reset is dropped, never the session. A burst of anonymous requests
    through a correct qits-public never ends the session.
  - *Per session, only qits-public itself can cause these:* more than 5
    ping requests a second (burst 20; hashicorp/yamux v0.1.2 starts a
    goroutine per ping); a write to qits-public
    that makes no progress for `WriteTimeout` (the proof that qits-public
    does not read).
  qits-public can wrap its own connections with `LimitSession`. When a
  claimed session ends, an INFO line says why, at most once a second. A
  `revoked` line is logged at most once a second, 10 prefixes of 200 bytes
  at most. The
  WARN (`refused streams from qits-public over the cap`) is logged at
  most once a second with `refused`, `active` and `maxStreams`.
- Check the caller as on any other route: qits-public authenticates nobody.

## downloadkey

A download key (qits-5197) is `qk1.<kid>.<payload>.<sig>`, 135 characters, every part unpadded
base64url: `kid` the first 8 bytes of sha256 of the issuer's Ed25519 public key, `payload` the key
id (16 random bytes) and the expiry (uint64 big endian, Unix seconds), `sig` Ed25519 over
`"qits-download-key/1\n" + kid + "." + payload`.

- `Issue(priv, id, expiry)` signs one; `NewID()` is a key id from crypto/rand; `KID(pub)`;
  `IDText(id)` is the key id as an `ended` line names it (22 characters).
- `Parse(key)` checks only the shape (`ErrMalformed` otherwise, canonical base64url only);
  `Parsed.Verify(pub)` the kid and the signature; `Parsed.Live(now)` is `now` before the expiry,
  so a key is dead at its expiry. Whether the issuer ended it is the entry's check.
- `FromToken(token, prefix)` reads the key out of a join token `<prefix><key>~<secret>`; `prefix` is
  the whole fixed part before the key (onboarding: `qits_onb_<k>_`).
- The test vector (seed 0x00..0x1f, key id 0x10..0x1f, expiry 4102444800) is a literal in
  `downloadkey_test.go`; qits-public-service and public-ingress-goservice assert the same string.

## publicgrant

What a service may publish at the public ingress (qits-5263): paths of its project's public host,
who may ask under each, the cookies it may set there, and whether it issues download keys. The
deployer builds a `Grant`, the idp stores it and states it in the service's token (the claim
`publicgrant.Claim`, `public_endpoints`), the CA copies it into the workload certificate, and the
ingress reads it from there. All four use this package, so a rule is changed here only.

```json
{"host":"nodes.public.example.org","issuer":false,"paths":[{"path":"/join","access":"open","cookies":["state"]}]}
```

```
urn:qits:public:nodes.public.example.org/join?access=open&cookie=state
urn:qits:public-issuer:nodes.public.example.org
```

- `Parse(raw)` is strict: an unknown or duplicate member, trailing data, more than 4096 bytes or a
  broken rule is an error. `Encode()` sorts, so equal grants give equal bytes.
- **`Parse` and `FromURIs` do not compare the domain.** Call `Validate(domain)` with `QITS_DOMAIN`
  after them.
- `FromURIs(uris)` returns `stated`: whether a URI had one of the two prefixes. **An error means
  "it states something, but nothing is granted"**, so never fall back to another source then. Only
  `stated == false` is a certificate that says nothing. Other URIs, such as the principal's, are
  ignored.
- `Merge(a, b)` is what two releases of a service state together: the paths of both, `key` before
  `open`, the cookies of both. Two valid grants can be over a limit together, which is an error.
- The rules: the host is `<project>.public.<domain>`, at most 253 characters. At most 32 paths of
  200 characters, `/seg(/seg)*` with segments `[a-z0-9][a-z0-9._-]*`, none twice, nested ones are
  fine. `/`, `/q`, `/.well-known`, `/auth`, `/idp`, `/authorize`, `/token`, `/oauth`, `/oauth2`,
  `/oidc` and all below them are reserved (`IsReserved`). `access` is `open` or `key`, with no
  default. At most 4 different cookie names over all paths, `[A-Za-z0-9][A-Za-z0-9_-]{0,31}`, none
  of them a platform login cookie's. An issuer has a path.
- A grant without paths is valid and grants nothing (`Empty`). It has no URIs.

## cors

`cors.Middleware(domain)` (domain `QITS_DOMAIN` when empty) gives browsers the
edge's rules (`EdgeCors`), narrowed (qits-3523): an `Origin` that is a
private platform page, https and no port, is echoed with
`Access-Control-Allow-Credentials`. A private page is the door
`qits.<domain>`, or one application `<app>.qits.<domain>` (one label).
Never admitted: the apex `<domain>` and `node.<domain>` (both resolve to the
public address, where qits-public answers), the public hosts
`public.<domain>` and `public.qits.<domain>` (they serve the public internet and
may be hostile) and any name under them, `Origin: null`, deeper names, and other projects' hosts.
The same rule decides the `SessionGate` origin check, the WebSocket bearer
and the `SessionGate` login return host (any other host returns to
`qits.<domain>`); a loopback page (`http://localhost[:port]`,
`http://127.0.0.1[:port]`) is echoed without credentials; other origins get no
`Access-Control-Allow-Origin`. An admitted preflight is answered 204 before any
auth (max-age 600). The middleware owns every `Access-Control-*` header, sets
`Vary: Origin` on every response, and exposes `Location, ETag, Retry-After,
Content-Disposition, Link`. `cors.MiddlewareWithOptions` can additionally opt
in (`AllowPrivateSubdomainsBearerOnly`) to echo private sibling project origins
(`<project>.<domain>` and `<app>.<project>.<domain>`, excluding `public`,
`nodes`, `node` and `qits`) without `Access-Control-Allow-Credentials` for
bearer-authenticated cross-subdomain SPAs.

## Adopting direct access (qits-3260)

1. Release A: add `tls: wildcard` to `.config/qits/deployments.yml` and serve
   through the packages. The edge still owns the name and proxies to 8080.

   ```go
   tokens, err := auth.FromEnv()
   validator := auth.NewValidator()
   norm := &auth.Normalizer{Validator: validator, Client: tokens,
   	HealthPaths:    []string{"/myapp/q/health/live", "/myapp/q/health/ready"},
   	AnonymousPaths: []string{"/myapp/api/public"}} // audit: what may be anonymous?

   mux := http.NewServeMux()
   probes.Register(mux)
   mux.Handle("GET /myapp/api/things", validator.Middleware(auth.RoleAdmin)(things))
   // registry or mirror only:
   //   norm.Realm = true
   //   mux.Handle("/token", &auth.DockerRealm{Normalizer: norm})  // outside the Normalizer
   // pages only:
   //   gate := &auth.SessionGate{Client: tokens, Paths: []string{"/myapp/ui"}}

   var h http.Handler = norm.Middleware(mux)
   // h = gate.Middleware(h)
   h = cors.Middleware("")(h)
   h = httpx.Middleware(h)

   src, err := tlsserve.FileSourceFromEnv() // nil without tls: wildcard: plain only
   err = tlsserve.Serve(ctx, h, tlsserve.Options{Source: src})
   ```

   Done when `curl https://<host>…` through the service's VIP works, an
   anonymous request is refused by the service itself, and the edge path
   still works.
2. Add the ingress rows to the idp pact: `contracts.IdpCalls{…, Grant:
   auth.PactGrant, IntrospectToken: auth.PactIntrospectToken,
   IntrospectSession: auth.PactIntrospectSession}`.
3. Release B (cutover): `ingress: direct`. qits-dns points the name at the
   service. Rollback is `ingress: edge`.
4. After qits-3261 the plain port answers health only (a later default of this
   library).

## httpx

- `Middleware` continues the caller's trace (W3C `traceparent`, always, even
  without a telemetry setup), opens a SERVER span with `qits.caller`, and puts
  the headers on the context: `httpx.From(ctx)`. A malformed causation id is
  dropped, not refused.
- **The origin trace id** (`X-Qits-Origin-Trace-Id`, qits-http-core's
  `ChainContext`): the trace id of the chain's first call, which qits-toggles
  freezes its answers for. `Middleware` starts every request's chain at its
  own trace id (else a random one), on behalf of nobody, so
  `From(ctx).OriginTraceID` is set in every request, and records it as
  `qits.origin_trace_id`. `Transport` sends the context's origin, else
  (outside a request) the current span's trace id. `WithOrigin(ctx, id)`
  continues a chain outside a request.
- **Only a plain service client states a chain** (qits-auth-core's
  `ChainRule`, qits-3430). The edge strips `X-Qits-*` from every caller but a
  qits:system bearer; this is the second wall. `auth.Validator.Middleware`,
  inside `httpx.Middleware`, settles the chain once the bearer is checked: a
  plain service client (`Claims.PlainServiceClient`: qits:system, no
  `context_kind`, no `credential_type`, no `act`, not a `dyn-` client) inherits
  a well-formed `X-Qits-Origin-Trace-Id` (32 lowercase hex, not all zeros) and
  `X-Qits-On-Behalf-Of`; a person, an agent, an exchanged token or a `dyn-`
  client starts its own chain on behalf of its own `sub`; a route without
  `Validator.Middleware` keeps the anonymous chain. A service that checks
  bearers with `Validate` itself calls `auth.SettleChain(ctx, claims)`. The two packages meet
  through a context key (`chainseam.go`, copied in both), not an import.
- `Transport` / `NewClient(tokens)` sends `traceparent`, `X-Qits-Caller`
  (`OTEL_SERVICE_NAME`), `X-Qits-Environment`, `X-Qits-Origin-Trace-Id`,
  `X-Qits-Causation-Id`, and `X-Qits-On-Behalf-Of` from the context. It never overwrites a header the request already
  has. With a token source it sends the bearer and, after a 401, gets a new
  token and tries once more when the body can be replayed.
- **The bearer goes only to platform hosts.** It is the service's qits:system
  credential, so `Transport` attaches it only where `BearerAllowed` says: https
  on the default port to `qits.$QITS_DOMAIN` or `<app>.qits.$QITS_DOMAIN` with
  one label, to exactly `https://nodes.$QITS_DOMAIN` (qits-5014), plus the
  origins in `Transport.AllowedHosts` (for
  example `http://dev-qits-idp:8080`). `nodes.$QITS_DOMAIN` must be written as
  such: with user info, upper case, a trailing dot or another port it gets none.
  A name below it (`<node>.nodes.$QITS_DOMAIN`,
  `public.<node>.nodes.$QITS_DOMAIN`) never gets the bearer, even when listed.
  It is no signed-in page: `cors` and the `SessionGate` do not admit it as an origin. **A public host never
  gets the bearer, even when listed:** `public.$QITS_DOMAIN` (approved public
  endpoints, qits-5005), `public.qits.$QITS_DOMAIN` (qits-public) and every name
  under them, in any case, with a trailing dot, on any port. A host name with a
  letter outside ASCII counts as public; write it in its `xn--` form. Without
  `QITS_DOMAIN` no host is known to be public. A request to a
  public host with an `Authorization` the caller set itself fails and is not sent
  (qits-5079), whether the client has a token source or not; without one it goes
  out. A `Cookie` is the caller's to answer for: `httpx` never sets or judges one. Look-alikes (`qits.<domain>.evil.com`,
  `evilqits.<domain>`), plain http and other ports get none, and no token is
  fetched for them. A redirect to another host carries no Authorization header,
  not even one the caller set. Do not use this client for outside URLs except
  through the allowlist; never add an outside host to it. `telemetry` and
  `trust` apply the same rule (`Options.AllowedHosts`, `Anchors.AllowedHosts`,
  `Workload.AllowedHosts`).
- **HTTP metrics.** `Middleware` records `http.server.request.duration`
  (seconds; its count is the request count) by `http.request.method`,
  `http.route` (the pattern of the `ServeMux` it wraps), `http.response.status_code`,
  `url.scheme` and `error.type` (5xx), and `http.server.active_requests`.
  `Transport` records `http.client.request.duration` by method,
  `server.address`, `server.port`, status and `error.type`. They go to the
  global meter provider, so they export once `telemetry.Setup` has run.
- `CallerGone(r, err)` says that `r` failed only because its own caller went
  away; a door logs that at debug and every other failure at error (qits-4800).
  A call beneath that was cancelled or timed out while the caller waits, a
  deadline of the server's own and a body that broke off are not it. `err` must
  wrap its cause (`%w`). `auth` applies the same rule to its own log lines
  (`callergone.go`, copied in both).
- `WithCausation(ctx, id)` sets the causation id for calls made outside a
  request, for example while handling an event.

## telemetry

`Setup` installs global trace, metric and log providers that export to
`<endpoint>/v1/traces`, `/v1/metrics` and `/v1/logs`, sets the W3C propagator,
and returns a shutdown function that flushes. Without an endpoint it returns
`ErrNoEndpoint` and the service runs without export. `telemetry.Logger(name)`
is a `*slog.Logger` whose records are exported as OTLP logs; it exports named
primitive types as their plain values and `fmt.Stringer` values (such as UUIDs,
and slices of either) as strings, with no extra allocation when a record holds
only plain attributes, errors or byte slices.

**A sender that is not a service** (a daemon that starts other people's
programs, qits-5124) uses these; a service needs none of them:

```go
shutdown, err := telemetry.Setup(ctx, telemetry.Options{
	Tokens:             tokens, // asked for every request, so a renewed token is used at once
	ResourceAttributes: map[string]string{"service.name": "qits-workspace-godaemon", "service.version": version},
	NoMetrics:          true,
	OnRefused:          func(status int) { stdout.Warn("telemetry is refused", "status", status) },
})
defer func() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = shutdown(ctx)
}()
```

- `ResourceAttributes` win over `OTEL_SERVICE_NAME` and
  `OTEL_RESOURCE_ATTRIBUTES`.
- `NoMetrics` sends no metrics request and leaves the process environment
  alone: `Setup` writes to it only for the SDK's own metrics.
- `OnRefused` makes a 401 or 403 pause every export for `RefusalPause` (10
  minutes); what falls into the pause is dropped. It is told once, and again
  only for a refusal after an accepted export. Without it, every batch is sent
  and refused.
- Spans and records never wait for the collector: each kind has a queue of
  2048, and what is too much is dropped. The shutdown waits as long as its
  context allows, so give it a deadline: with none, a collector that does not
  answer can hold it for 30 seconds per batch.
- Other failures (a collector that is away, 429, 5xx) go to otel's error
  handler, by default a line on stderr. A handler set with
  `otel.SetErrorHandler` must not log through the exported logger: each failed
  export would make the next one.
- To keep log attributes inside the process, wrap `Logger(name).Handler()` in a
  handler that passes only listed keys, next to an unfiltered one for stdout
  (`slog.NewMultiHandler`). The list and the redaction are the caller's, so the
  library has no option for it; `telemetry/example_test.go` has a tested handler
  to copy.

`Setup` also starts the metrics every service exports, the Go counterpart of
the JVM metrics Quarkus exports. Nothing to call or configure:

| Series | From |
|---|---|
| `go.memory.used`, `go.memory.limit` (only with `GOMEMLIMIT`), `go.memory.allocated`, `go.memory.allocations`, `go.memory.gc.goal`, `go.goroutine.count`, `go.processor.limit`, `go.config.gogc`, `go.schedule.duration` | `contrib/instrumentation/runtime` |
| `go.gc.cycles`, `go.gc.cpu.time` | `runtime/metrics` |
| `process.cpu.time` (by `cpu.mode`), `process.memory.usage` (resident), `process.memory.virtual` | getrusage, `/proc/self/statm` |
| `container.cpu.time` (by `cpu.mode`) | the container's cgroup v2 (`cpu.stat`) |
| `otel.sdk.*` | the SDK's own metrics: `Setup` sets `OTEL_GO_X_OBSERVABILITY=true` unless it or `OTEL_GO_X_SELF_OBSERVABILITY` is set, so `false` turns them off |

`container.cpu.time` covers the whole cgroup, so child processes (git in
qits-githost-goservice) count; the `go.*` and `process.*` series do not.
Without cgroup v2 (or outside Linux) `container.cpu.time` and the `process.*`
series are absent.

`container.memory.*` is not exported by a Go service itself (qits-4241):
qits-system-goservice samples every service container's cgroup with
`cgroupmem` (qits-3830) and exports `container.memory.usage`, `.peak`,
`.limit`, `.anon`, `.file` and `.events` under the service's own
`service.name`, with `container.id`. Use its `container.memory.usage` to
compare a Go service with a Java service's `jvm.memory.used`.

## cgroupmem

Reads what a cgroup v2 directory says about memory and CPU: the reading
service's own, or another container's through the host's cgroup mount bound
into the reader (qits-3830). Plain file reads only, so a test builds a temp
tree; every package builds on every OS, and off Linux there is simply nothing
to read.

- `Read(dir) Sample`: `Current` (`memory.current`), `Peak` (`memory.peak`),
  `Max` (`memory.max`), `Anon` and `File` (`memory.stat`), all bytes;
  `Events` (`memory.events` `max`, `oom`, `oom_kill`, each only when present);
  `CPUUser` and `CPUSystem` (`cpu.stat` `user_usec`, `system_usec`, in
  seconds). A missing file or a value that is not a number leaves the field
  nil, and `Max` is nil when `memory.max` is `max`. It never fails: a cgroup
  that went with its container reads as an empty `Sample`.
- `Locate(root, containerID, driver) string`: a docker container's cgroup
  directory under the host cgroup root. `systemd` tries
  `system.slice/docker-<id>.scope`, `cgroupfs` tries `docker/<id>`, any other
  driver both; if that directory is absent, the tree is searched breadth first
  at most three levels deep for a directory named `docker-<id>.scope` or
  `<id>`. `""` when not found, and for an empty id or one with `/` or `..`.
  Follows qits-system-runner-daemon's `MemorySampler`.

`telemetry` reads its own cgroup's CPU (`container.cpu.time`) with the same
code: `telemetry/cgroupread.go` is a copy of `cgroupmem/read.go` (only the package line differs), held equal
by `cgroupreadcopy_test.go`, because the packages never import each other.

## trust

- `NewAnchors(url, tokens)`: `Poll` fetches with `Accept: application/x-pem-file`,
  the bearer and `If-None-Match`, accepts a bundle only when every certificate
  is a CA, keeps the old bundle on any failure, and retries once with a new
  bearer after a 401. `Run` polls every 10 min (every 30 s until the first
  bundle) and logs one warning per run of failures.
- `Pool()` is the system roots plus the anchors plus `QITS_TRUST_ANCHORS`.
  Build a new transport from it when the anchors change.
- `Workload` keeps a workload certificate: an EC P-256 key made in the process,
  a CSR with an empty subject sent to qits-certificates with the bearer, renewal
  at two thirds of its life. `GetClientCertificate` fits `tls.Config`. Pact:
  pass `IssueWorkload: trust.PactIssueWorkload` to `contracts.CertificatesPact`;
  `Guard` asks for it when the code uses `trust.Workload` or `trust.IssueWorkload`.

## db

- `ConnString` turns `jdbc:postgresql://host:port/db?…` plus user and password
  into a pgx connection string. It maps `sslmode`, `ssl=true`, `currentSchema`,
  `ApplicationName`, `connectTimeout` and the `ssl*` files, and refuses any
  other parameter rather than dropping it. Its errors never repeat the URL, which may
  hold a password; `Redact` prints one without user information and without
  `password`, `sslpassword` and `sslkey`.
- `Pool` embeds `*pgxpool.Pool`. Its `Acquire`, `Exec`, `Query`, `QueryRow`,
  `Begin`, `BeginTx` and `Ping` wait while a connection cannot be made: SQLState
  class `08`, `57P03` (starting up), or a refused or dropped connection, for up
  to 14 s, every 250 ms. The wait happens before any statement is sent, so it
  is safe for writes. A wrong password (`28P01`) fails at once.
- `Retry(ctx, fn)` repeats a block of work whose connection died mid-flight,
  for up to 15 s. `fn` must be safe to run twice.
- `Migrate(ctx, pool, fsys, opts)` applies `V<4 digits>__<name>.sql` files
  (`V0001__create_things.sql` to `V9999__…`) in version order, each in one transaction with its history row, under a postgres
  advisory lock, so two replicas never migrate at once. The history is its own
  table, `schema_migrations` (version, name, sha256, applied_at). It refuses a
  file changed after it was applied (sha256), an applied version below the
  newest file that has no file, and a new file older than the newest applied
  version. A version above every file is fine: a newer release applied it. A
  failing script rolls back and leaves no row. Every Go service starts with a
  fresh database of its own and never takes over a Java service's (owner
  ruling), so there is no Flyway compatibility. The version is zero-padded to
  exactly four digits (owner ruling), so the name order is the version order,
  which is the order sqlc reads the folder in; `V0001` is version 1 in the
  history table. Unpadded (`V1__`), shorter or longer versions, `V0000`, dotted
  versions, repeatable (`R__`) and undo scripts are refused, with a message
  naming the expected form; non-transactional statements (such as
  `CREATE INDEX CONCURRENTLY`) are not supported.

The postgres tests use the package's embedded Postgres (a test-only copy of
`pgtest`, see below), so they need only what `pgtest` needs.

## pgtest

For tests only. It gives tests an embedded Postgres, as the Java services'
tests do with zonky's embedded-postgres: the same binaries
(`io.zonky.test.postgres`, version `pgtest.Version`, the Java poms'
`zonky.postgres-binaries.version`), fetched from Maven Central through
qits-mirror with `github.com/fergusstrange/embedded-postgres`.

```go
func TestMain(m *testing.M) { os.Exit(pgtest.Run(m)) }

func TestSomething(t *testing.T) {
	dsn := pgtest.Database(t, migrate) // a fresh database, migrated, dropped after the test
	…
}
```

- **`Database(t, migrate)`** makes a fresh database named
  `pgtest_<process>_<n>`, runs `migrate(ctx, dsn)` on it (nil for none) and
  returns its DSN. It is dropped `WITH (FORCE)` when the test ends, so an open
  connection does not keep it; register the pool's cleanup after calling
  `Database`, and the pool closes first. A migrate error fails the test. It
  takes a DSN, not a `db.Pool`: a service's testkit wraps it in a few lines
  (open the pool, apply the migrations).
- **`Copy(t, migrate)`** is `Database` for a service whose tests all start from
  the same migrations: `migrate` runs once per `go test` run, whose packages
  share the result, and each test gets a copy of it. One `migrate` function must
  mean the same migrations in all of the run, and close its connections.
- **`DSN(t)`** is a database private to the test process (`pgtest_<process>`),
  made on first use and dropped by `Run`: nothing another package does is
  visible in it. It is not the server's `postgres` database, and its name is
  not fixed: swap the database of a DSN through `url.URL.Path`, never by
  replacing `/postgres` in the string. Tests of one package share it; give each
  its own schema, or use `Database`.
- **`AdminDSN(t)`** is the server's `postgres` database as the superuser, for
  cluster-level work: roles, other databases, `ALTER SYSTEM`. The server is
  shared with other processes, so every role or database made through it must
  have a process-unique name, and nothing changed through it may outlive the
  test.
- **A test never skips for its database.** All three fail the test when
  Postgres cannot start, and also when `Run` is not in `TestMain`.
- **One server for every test process.** The server is shared by every
  process of the same user, temporary directory (`TMPDIR`) and `Version` on
  the machine: every package process of a `go test ./...`, and a concurrent
  run of another repository too. It lives in
  `$TMPDIR/qits-pgtest-<uid>/<Version>-p<protocol>/`, beside `server.json`
  (port and instance) and two lock files. Each attached process holds a shared
  `flock` on `members.lock` for its whole life; `control.lock` serialises
  starting, attaching and leaving. The first process starts the server, the
  others attach (checking the random `qits_pgtest.instance` it was started
  with, never a port or pid alone), and the last to leave in `Run` stops it
  (`pg_ctl stop -m immediate`) and removes its directories. Membership is a
  kernel lock, so a killed process leaves no stale count: the others keep the
  server, and when the last one was killed, the next process to attach finds
  no members, stops the orphaned server and starts a fresh one. A serial run
  (`-p 1`) starts one server per package, as before. Unix only.
- **The data is in memory** (qits-5442): in `/dev/shm/qits-pgtest-<uid>-<hash>`
  where `/dev/shm` has at least 450 MB free, else in the server's directory on
  the disk. `fsync=off` alone still writes everything to the disk, gigabytes in
  a run. The data counts as used memory of the container. Start a container
  with `--shm-size 1g`: docker's default of 64 MB means the disk.
- **Postgres dies first, and says why.** Its processes have the highest OOM
  score (`oom_score_adj` 1000), so the kernel kills them before the compiler
  and the tests. Each attached process watches the server. When it dies under
  its tests, they remove its data, which frees the memory, and print the
  reason: `OUT OF MEMORY`, `NO SPACE LEFT` or neither, with what to do. The
  package fails with that reason.
- **At most 300 MB of data**, on the disk too. Above it pgtest stops the
  server with `TOO MUCH TEST DATA` and names the largest database: some test
  does not remove what it made.
- **The server is frugal.** `fsync`, `synchronous_commit` and
  `full_page_writes` off; at most about 32 MB of WAL;
  16 MB of shared buffers;
  `dynamic_shared_memory_type=mmap`; no parallel workers; autovacuum every
  second, because each dropped test schema leaves dead rows in the system
  catalogs; `max_connections=500`, for every package's pools on one server;
  `127.0.0.1` only, no unix socket. A testkit needs no `ALTER SYSTEM` tuning
  of its own.
- **`QITS_PGTEST_DSN`** names a Postgres to use instead: a superuser (or
  `CREATEDB`) `postgres://` URL. pgtest then starts, locks, tunes and stops
  nothing; `DSN`, `Database` and `AdminDSN` hand out databases on that server
  exactly as on the shared one (`AdminDSN` is the URL itself), and `Run` drops
  the process's database. A killed process leaves its databases there. The
  value is never printed.
- **The binaries come through qits-mirror** (`QITS_MAVEN_CENTRAL_URL`, which
  must be https under `qits.$QITS_DOMAIN`, else built from `QITS_DOMAIN`).
  `pgtest` downloads the one jar it needs and its `.sha256` itself, checks the
  sum, and puts the `.txz` the jar holds in the library's cache
  (`<user cache dir>/qits-pgtest`). The library is given a repository URL it
  cannot fetch, so it never downloads anything.
- **The credential is go's**: `GOAUTH` (go help goauth), the same answer go
  gets for GOPROXY. In CI that is the step's GOAUTH command, the run's bearer;
  on a workstation GOAUTH is unset and means netrc (`NETRC`, else `~/.netrc`).
  It is sent only on the two URLs `pgtest` builds, and no redirect is
  followed.
- **The process runs as a normal user.** initdb refuses root, as with zonky;
  the ci-slot image runs steps as uid 1001.
- `db` and `entitydocs` carry a test-only copy (`db/pgtest_test.go`,
  `entitydocs/pgtest_test.go`), because no package of this module imports
  another; `pgtestcopy_test.go` holds them equal. The whole mechanism stays in
  `pgtest/pgtest.go` for that reason. A change to the server's files or start
  parameters bumps `protocol`, so two versions never attach to each other's
  server.

## publishes

For tests only. A `publishes.Recorder` hears every event the service's bus is
asked to publish and keeps the distinct names published inside its window,
between `Start` and `Stop` (sorted; an empty list when none were). It is
qits-eventstream-javalib's `PublishedEvents`, with the same rules:

- **The name** is the event's `Name` as its author gave it, the name a
  listener subscribes to, without `NamePrefix`.
- **The window is the recorder's, not the request's.** Every publish inside it
  counts, from any goroutine: one the request spawned, or one made with a
  context that does not descend from the request's (the replay cannot reach
  the server's request context anyway). A publish after `Stop` is not
  recorded, so an event a handler publishes asynchronously after it answered
  is not in the golden master, as in Java. Open one window at a time;
  `CheckGoldenMasters` opens one per recorded request.
- **Outside a window it keeps nothing**, so one recorder per test package
  cannot leak one test's events into the next.
- **Nothing in production.** Whatever publishes calls the observer only in a
  test that hands it one; with none, a publish does nothing extra. Call it
  first, before anything can refuse the event, as the Java bus does before its
  enabled check.

A provider adopts it in its golden-master test. Its test bus (the `testkit.Bus`
fake the Go providers record against) tells the recorder every event, and the
replay gets the recorder:

```go
// the test bus gains a field Observe publishes.Observer; its Publish, first:
if b.Observe != nil {
	b.Observe(ctx, e.Name)
}

recorder := &publishes.Recorder{}
bus := &testkit.Bus{Observe: recorder.Observe}
contracts.CheckGoldenMasters(t, contracts.GoldenOptions{BaseURL: srv.URL, Setup: setUp, Prepare: bearer, Publishes: recorder})
```

Then it runs `QITS_GOLDEN_UPDATE=true go test ./<its contracts package>/` once
and commits `golden-masters/index.json`, which now says `"publishesRecorded":
true` and names each operation's `publishes`. From then on the replay fails
when a request publishes other events than the index records.

A Recorder keeps names only. To record what the events contain too, give
`CheckGoldenMasters` the events themselves (`GoldenOptions.PublishedEvents`
instead of `Publishes`; see "contracts", "Payloads of published events").

A test that publishes through a real qits-eventstream-golib `Bus` needs the
same hook on the bus (an observer option, not there yet).

## health

`Registry.AddLiveness` / `AddReadiness` take `func(ctx) error`. Each probe runs
its checks in parallel with a 5 s timeout each and answers SmallRye's body
(`{"status":"UP","checks":[…]}`), 200 when all are UP and 503 otherwise. Keep
liveness checks local: a database that is down is a reason not to take
traffic, not a reason to restart.

## live

For what changes too often for qits-events, such as the steps of a build or the
memory of a lease: the service that has the rows tells them to whoever has a
stream open. What another part acts on later stays on qits-events; this stream
keeps nothing. The package's documentation has an example for each use.

**Serving.** One `Hub` for the service, made with the context the service shuts down with:

```go
hub := live.NewHub(ctx, live.Options{})

// after the commit, wherever a lease is written
hub.Publish(live.Frame{Kind: "lease", ID: l.ID, Row: l, Rev: l.Version, Scope: l.OwnerApp})
hub.Publish(live.Frame{Kind: "lease", ID: l.ID, Gone: true, Rev: l.Version})
// for lists: only which rows to read again, at most one frame a second
hub.Touch("requests", project, "qits-x-rr-1", "qits-x-rr-2")

// the handler of an operation with x-qits-raw and text/event-stream
err := hub.Serve(w, r, live.Subscription{Sees: mayHave, State: readRows, Until: tokenExpiry})
```

- The reader gets the present rows, `ready`, and each change. After a reconnect it gets the same
  again; a row that is missing from the state has ended.
- `Sees` is asked about every frame, those of `State` too. A row that leaves a subscriber's scope is
  `gone` for it. Nobody is told of a row they never had.
- For each connection the hub keeps the newest unsent frame of a row, so a slow reader misses states
  in between, never the last one, and no publisher waits. A write that takes 10 s ends the stream.
- `Rev` must grow with each change of a row. Without it a frame that was read earlier but published
  later wins.
- Two instances run during a deployment, and `Publish` reaches the streams of its own only.
  `Options.Look` is called every 5 s while somebody is connected and publishes what changed in the
  database since the given time.
- `Serve` returns an error only while nothing is written: `ErrTooMany` and `ErrClosed` are a 503.
- A middleware that wraps the `ResponseWriter` needs `Unwrap`, or the stream is not flushed.

**The frames** are unnamed server-sent events with one JSON object each, which the web app's
`EVENT_SOURCE` reads as it is:

| Data | Meaning |
|---|---|
| `{"kind":"lease","id":"…","row":{…}}` | the row, new or changed |
| `{"kind":"lease","id":"…","gone":true}` | the row ended |
| `{"kind":"requests","ids":["…"]}` | these changed (`Touch`) |
| `{"kind":"ready"}` | the present state is complete |
| `{"kind":"ping"}` | every 25 s |

`EVENT_SOURCE` reconnects when a stream ends, and gives up for good on any answer but 2xx, such as
the 503 of a service that shuts down. A page opens it again itself when it is `CLOSED`.

**Over a WebSocket.** `ServeSocket` carries the same frames, one per message, for a client that changes what it wants
without a new connection (nodes-153). Each message of the client is the whole of what it wants:

```go
conn, err := websocket.Accept(w, r, …) // any library: Socket has only Read and Write
err = hub.ServeSocket(r.Context(), socket{conn}, live.SocketOptions{Until: tokenExpiry,
	Subscribe: func(ctx context.Context, message []byte) (live.Subscription, error) { … }})
// close conn by what err is: nil, ErrClosed, ErrTooMany, ErrNothingAsked, or your own of Subscribe
```

`socket` only passes `Read` and `Write` on. `ServeSocket` leaves its last `Read` waiting, since cancelling that would cut the
connection before a close code is sent, so **always close `conn` after it**: that ends the `Read`.

After each message come the rows that the client does not have as they are, `gone` for those that left its list, and
`ready`. What the caller may see is decided in `Subscribe`, for each list anew. The first one has to come within 10 s.
A client that changes its list numbers its messages; put the number in `Subscription.List`, and the `ready` of that list
is `{"kind":"ready","list":7}`.

**Listening.** `Listen` blocks until its context ends:

```go
go live.Listen(ctx, live.ListenOptions{
	URL: base + "/system/api/live", HTTP: httpx.NewClient(tokens),
	Frame: put, Ready: endAllThatAreMissing, Lost: markStale,
})
```

It connects again after 0.5 to 1 s, and up to 30 s later while that fails. It leaves a connection
that says nothing for 60 s. A 404, or a web page instead of a stream, is an older service: `Lost`
gets `ErrNotSupported`, and it asks again after 30 to 60 s. The call guard (`contracts.Guard`) wants
an exclusion for `live.Listen` that names the service.

## ids

`ids.New()` returns an RFC 9562 version 7 UUID: the creation millisecond, a
12-bit counter within the millisecond, 62 random bits. Ids from one process
sort in the order they were made, as UUIDs and as strings. `ids.Parse` reads
any version.

## refs

`refs.Scan(text)` returns the references a text makes: non-overlapping, in text
order, never inside an inline code span or a fenced block. Built-in kinds are
`release-request` (`<prefix>-rr-<n>`), `idea` (`<slug>-i-<n>`, value as written,
or `idea:<uuid>`, value the lower-cased uuid), `work-item` (`<slug>-<n>`) and
`mention` (`@name`, value lower-cased, never inside an email address). Where
kinds overlap the higher `Priority` wins, so a release request or an idea is
never also a work item. `refs.Mentions(text)` gives the
deduplicated mention values in first-seen order. `refs.Register(Kind{...})` adds
a kind to the default registry; tests use `refs.NewRegistry()` to stay clear of
it. Golden cases: `refs/testdata/scan.json`.

## contracts

A Go service's contract tooling, the same as the Java and JS services have.
The service declares its contracts in `.config/qits/release.yml` and calls
the package from one test package; it keeps no contract logic of its own.

### Adopting it in a new Go service

1. Declare the contracts in `.config/qits/release.yml`:

   ```yaml
   artifacts:
     - { type: docs, name: "@apidocs/<application>", path: docs/openapi.yml }
   contracts:
     application: <application>              # names the golden-master packages
     provider: <repository>                   # only for a provider: the name its consumers pact against
     golden-masters: { from: golden-masters/, packages: [maven, npm, go] }
     pacts:
       qits-idp-service: { packages: [maven] }    # one entry per provider this service calls
       qits-events-service: { packages: [maven] }
   ```

   qits-ci packs `pacts/*_<provider>.json` into the maven package
   `eu.wohlben.qits:<repository>-pacts-<provider>`, the package a Java consumer
   publishes, so a Java provider verifies it as it verifies any consumer (it
   pins the package in its pom). Golden masters become
   `eu.wohlben.qits:<application>-golden-masters` and
   `@qits/<application without qits->-golden-masters` and, with `go`, the Go
   module `qits.<QITS_DOMAIN>/<application>-golden-masters` (package
   `goldenmasters`, the tree as `FS`), which Go consumers build their pacts
   from. Each is published only when its content changed.
2. Serve the OpenAPI document at `<prefix>/q/openapi`: embed
   `docs/openapi.yml` and register `apidocs.Handler(doc)` on the health mux.
3. Register the routes on an interface (`Handle`, `HandleFunc`), so the OpenAPI
   check can record them.
4. Write one test package (see qits-githost-goservice `internal/contracts`):

   ```go
   func TestConsumerPacts(t *testing.T) {   // a provider only
   	contracts.Verify(t, contracts.Options{Request: provider.VerifyRequest{
   		ProviderBaseURL: srv.URL, StateHandlers: states}})
   }
   func TestGoldenMasters(t *testing.T) {   // a provider only
   	contracts.CheckGoldenMasters(t, contracts.GoldenOptions{BaseURL: srv.URL, Setup: setUp, Prepare: bearer})
   }
   func TestOpenAPI(t *testing.T) {
   	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{Register: registerRoutes})
   }
   func TestRoles(t *testing.T) {
   	contracts.CheckRoles(t, contracts.RolesOptions{
   		Golden:        contracts.GoldenOptions{BaseURL: srv.URL, Setup: setUp}, // no golden masters: BaseURL alone
   		Authorization: func(t *testing.T, roles ...string) string { return "Bearer " + idp.Mint(t, roles...) },
   	})
   }
   // idpgm "qits.<QITS_DOMAIN>/qits-idp-golden-masters", eventsgm "qits.<QITS_DOMAIN>/qits-events-golden-masters"
   func ownPacts(t *testing.T) []contracts.ConsumerPact {
   	return contracts.Merge(t, // joins pacts that write one file
   		contracts.IdpPact(t, idpgm.FS, contracts.IdpCalls{Discover: auth.PactDiscover, JWKS: auth.PactJWKS, Mint: auth.PactMint}),
   		// with auth.Normalizer, DockerRealm or SessionGate, also Grant: auth.PactGrant,
   		// IntrospectToken: auth.PactIntrospectToken, IntrospectSession: auth.PactIntrospectSession
   		contracts.EventsPact(t, eventsgm.FS, contracts.EventsCalls{Publish: eventstream.PactPublish, Body: eventstream.PactEventBody}),
   		// with toggles.New: contracts.TogglesPact(t, togglesgm.FS, contracts.TogglesCalls{Bool: toggles.PactBool}, "<slug>")
   		// and, for each client of its own, a pact built from that provider's golden masters:
   		// contracts.MustReadGoldenMasters(t, othergm.FS, "qits-other-service").Pact(t, "<this repository>", nil, rows...)
   		// with tlscert.New / trust.Workload: contracts.CertificatesPact(t, certificatesgm.FS, contracts.CertificatesCalls{Fetch: tlscert.PactFetch, IssueWorkload: trust.PactIssueWorkload}),
   		// beside rows of its own to qits-certificates through the same library (trust.Anchors): Merge joins them
   	)
   }
   func TestOwnPacts(t *testing.T) { for _, p := range ownPacts(t) { p.Run(t) } }
   func TestEveryCallHasAPact(t *testing.T) { contracts.Guard(t, contracts.GuardOptions{Pacts: ownPacts(t)}) }
   ```

5. Run `QITS_GOLDEN_UPDATE=true go test ./...` once, review and commit
   `pacts/` and `golden-masters/`.
6. A service with a database also publishes its entity docs: see
   [entitydocs](#entitydocs).

### A provider of another project (qits-5163)

A repository of the project `qits` names no module or package that another
project releases (for example `nodes-control-golden-masters` of the project
`nodes`), in any `go.mod`, `go.sum`, `package.json` or `package-lock.json`. A
new platform bootstraps and releases with only its own project:
qits-bootstrap-gocli's seed reads every `go.mod` (nested modules too) and every
`package-lock.json`, and refuses a module it does not clone. Its
`TestSeedSiblings` fails the bootstrap's release on it, so a nested `go.mod` is
no way out. The other direction is open: another project may depend on the
platform's modules.

- Declare the contract as usual, in `contracts.pacts.<provider>` of
  `.config/qits/release.yml`, so the pact package is published.
- The consumer writes its pact from a committed copy of the provider's golden
  masters, under `internal/contracts/foreign/<provider>/golden-masters/`. In Go
  a small package there embeds it (`//go:embed all:golden-masters`,
  `var FS embed.FS`), and the test passes that FS to
  `contracts.MustReadGoldenMasters`, exactly as with a released module. In npm
  the test reads the directory by path; there is no
  `@qits/<provider>-golden-masters` dependency.
- The provider verifies the consumer's published pact in its own release,
  through `fetch deployed pacts`. That verification holds the contract.
- The copy is refreshed by hand, from the provider's released golden-masters
  module, when the consumer's calls change. No bump moves it. Example:
  `qits-projects-goservice/internal/contracts/foreign/nodescontrol`.

### Against a repository that is not released yet

CI builds a consumer's pacts from released golden masters and verifies the pacts
of deployed consumers. Locally, name the other checkout instead (qits-5150);
nothing is written into it, and nothing that could be committed into yours.

In the consumer's checkout, write its pacts from the provider's golden masters:

    work=$(go run qits.$QITS_DOMAIN/qits-integrations-golib/contracts/localmasters@latest <provider checkout>...) &&
      GOWORK=$work QITS_GOLDEN_UPDATE=true go test -run '^TestOwnPacts$' ./internal/contracts

`localmasters` makes the Go module that a release would publish from the
provider's `golden-masters/`, and a `go.work` that uses it and the consumer,
below the directory for temporary files. It is needed because the checkout has
no `go.mod` there, so a `go.work` or `replace` cannot name it. The provider need
not have had a release, nor the consumer's `go.mod` require it: the command says
when a release still needs that. The module is a copy, so run both lines again
after the provider recorded again. Every other command (`go vet`,
`TestEveryCallHasAPact`) takes the same `GOWORK`.

In the provider's checkout, verify the pacts the consumer wrote. The path is
absolute; it stands in for the deployed consumers' pacts:

    QITS_DEPLOYED_PACTS_DIR=<consumer checkout>/pacts go test -run '^TestConsumerPacts$' ./internal/contracts

An npm consumer reads the recordings from
`node_modules/@qits/<provider>-golden-masters/golden-masters`: replace that
directory by a link to the provider's. `npm ci` puts the released one back.

None of this reaches a release: `localmasters` refuses to run in CI, the release
sets `QITS_DEPLOYED_PACTS_DIR` itself, and qits-release refuses a `go.work`,
`replace` or npm lockfile that leaves the checkout, and golden masters copied
into it ("check go module origins", "check lockfile origins"). The release writes
the pacts again from released recordings, so a committed one from others is stale
there ("check pacts-go").

### What each part does

- **One file per pair (`Merge`).** A pact file is per consumer, provider and
  library (`ConsumerPact.File()`). When two pacts write one file, for example
  `CertificatesPact` beside a service's own rows of the anchors read, pass
  them through `contracts.Merge`: it joins their rows and listeners. `Guard`
  fails when two pacts write one file unmerged, since each `Run` would
  overwrite the other.
- **Provider verification (`Verify`).** With `Options.Provider` empty it reads
  `contracts.provider` and verifies the pacts the consumers PUBLISHED, for
  every deployed and rollback version: `QITS_DEPLOYED_PACTS_DIR` when set, else
  it runs `qits artifacts fetch deployed-pacts --provider <name>` itself (the
  go-service recipe's QA step has the CLI; on a workstation the signed-in CLI
  answers). A service never pins pact copies. Files are named by repository,
  `<consumer>_<provider>.json`, and found anywhere under the fetched directory.
  Each interaction is verified on its own (pact-go tells only whether the whole
  run passed): a copy of its pact file that holds it alone, `FilterDescription` set to
  `^<quoted description>$`. The report goes to
  `<repository root>/.qits-reports/pact-verification/go-<provider>.json`, in
  Pact-JVM's JsonReporter shape, one execution per interaction with
  `verification.result` `OK` or `failed` (PactGoVerificationReportParser in
  qits-platform-access-monorepo reads it). A provider that takes another over
  route by route sets `Options.Operations` to the operations it serves: only
  the interactions whose `qits-call` reference names one are verified and
  reported, the others are counted in the log, and an interaction that names
  no operation fails.
- **The verifier's limit (`DefaultRequestTimeout`).** pact-go waits
  `Options.Request.RequestTimeout` for every request the verifier sends, the
  `/__setup` call that runs a `StateHandlers` entry included: pact_ffi takes
  one timeout, so a set-up cannot get a longer one alone. pact-go's default
  is 10 s; `Verify` sets 60 s (`DefaultRequestTimeout`) when it is zero. A
  set-up past the limit makes pact-go fail with "the verifier failed to
  execute (this is most likely a defect in the framework)"; `Verify` times
  each set-up call (not the teardown) and fails the interaction with
  `setting up the provider state "<state>" took <d>, past the verifier's limit
  of <limit> ...`, or says it was still running when the verifier gave up,
  and logs a set-up past half the limit. Raise `RequestTimeout`, or make the
  set-up cheaper.
- **Consumer pacts (`ConsumerPact`, `Row`).** One row per call: the trigger,
  the provider state and its params (as the provider's golden masters record
  them), the operationId, the request and answer (pact-go's V4 builder), and
  the call through the service's real client. Each row runs against a mock
  server of its own; the pact gets the `qits-call`, `qits-trigger` and, for a
  library's call, `qits-via` references the platform reads. The normalised pact
  is compared with `pacts/<file>`; a difference only in the library version is
  rewritten in place, as in the Java kit.
  The mock server compares a value with a `{param}` by type only, so `Run` also
  records what the consumer sends (a proxy before the mock server) and fails a
  row whose path, query value, header or body field with a `{param}` is not the
  recorded one with the state's example. Paths are compared segment by segment,
  unescaped: `%3A` is `:`, but `%2F` is not `/`, and a trailing slash counts.
  Every request of the row counts; the same one may be sent more than once. The
  pact file does not change.
- **Pacts from golden masters (`GoldenMasters`, `GoldenRow`).** As in Java
  (qits-pact-consumer), a consumer builds its rows from the provider's golden
  masters instead of writing requests and answers by hand. It requires the
  provider's golden-masters Go module (the dependency bumps move it) and reads
  it with `ReadGoldenMasters(<module>.FS, "<provider repository>")`. A
  `GoldenRow` names the trigger, the state, the operationId, the body paths the
  consumer reads (`Consumes`, `keys[].kid`), the leaves and lists bound by value
  (`Exact`), extra request headers (`{param}` is a provider-state expression)
  and the response headers it reads. The request, its params, the status and
  the matchers come from the recording: `frozen.ids` a UUID regex,
  `frozen.instants` an ISO-8601 regex, other leaves by type, an array its
  recorded length (`listFilteredTo`: a minimum), except an array named in
  `AnyLength` (`pins[].shas`; same spelling as `Consumes`, `*` any one object
  key): matched by type with no length (min 0, no max), its template merged
  from every element recorded at that path, and refused when none is, as the
  Java kit's `anyLength`. Every element of a bound array is a copy of one
  template, so the consumer sees the first recorded one repeated, and the pact
  says nothing about which values the array holds. Two options do (qits-5252),
  here with `mentions` recorded as `["developer", "desk"]` and `names` as two
  sources:

  ```go
  Consumes:      []string{"mentions", "names[].application", "names[].path"},
  Exact:         []string{"mentions", "names[].application"},
  KeepsElements: []string{"names"},
  ```

  | A list named in | The consumer gets | The provider must answer |
  | --- | --- | --- |
  | none | the recorded number of copies of one template | that number of elements, each like the template by type |
  | `AnyLength` | one element, the template | any number, none included, each like the template by type |
  | `KeepsElements` | the recorded elements | that number of elements, each like the recorded one at its place, by type |
  | `Exact` | the recorded elements | exactly these values, in this order |

  - `Exact` takes a list of strings, numbers, booleans and nulls, mixed or not;
    an empty one is bound as empty. Name the list (`mentions`, not
    `mentions[]`). Use it when the consumer acts on a value in the list. A list
    of objects or lists is refused, as is one with frozen elements.
  - `KeepsElements` binds each element by its own shape, so the elements may
    differ in their keys or hold a null, which a template cannot. Elements of one
    shape may come in any order, since only types are compared. `Exact` may name
    a field of a kept list (`names[].application`): each element's own value is
    then bound at its place, and the order counts. A list inside another one is
    kept only when that one is kept too, since pact binds no length and no value
    below an array matched by type.
  - Refused: one list in two of the options; the `listFilteredTo` list, of which
    the provider may answer more; in `KeepsElements`, a path that names no
    recorded list or one with no element recorded.

  A library whose request is
  its own sets `Body`. A missing recording fails, naming the state it needs.
  `IdpPact` and `EventsPact` are the
  kits of the calls `auth` and qits-eventstream-golib make for a service; their
  probes (`auth.PactDiscover`, `auth.PactJWKS`, `auth.PactMint`,
  `auth.PactGrant`, `auth.PactIntrospectToken`, `auth.PactIntrospectSession`,
  `eventstream.PactPublish`, `eventstream.PactNewest`, `eventstream.PactAfter`)
  run the libraries' real request code. A service that listens for events also
  passes its durable listeners, so `EventsPact` holds their catch-up reads as
  the Java kit does: per listener the newest-event read it starts at (unless it
  replays from the epoch) and the first page, both `listEvents`:

  ```go
  contracts.EventsPact(t, contracts.EventsCalls{
  	Publish: eventstream.PactPublish, Body: eventstream.PactEventBody,
  	Newest: eventstream.PactNewest, After: eventstream.PactAfter, PageSize: eventstream.PactPageSize,
  	Listeners: []contracts.CatchUpListener{{ConsumerID: "my-consumer", Names: []string{"BuildSuccessful"}}},
  })
  ```
- **Call guard (`Guard`).** Reads the repository's non-test Go files. A function
  that builds a request with `net/http` is a call site
  (`<package dir>.<Func>` or `<package dir>.<Type>.<Method>`) and needs a row
  whose `Client` names it; a use of a library entry point in `Libraries` needs a
  pact holding its operations; every `eventstream.Listener` literal needs its
  ConsumerID in `EventsCalls.Listeners`, and every listener passed there must be
  in the code, as the Java guard holds listener classes to the pact (so write
  ConsumerID as a string literal or a string constant of the same package), and
  every event it subscribes to needs a message pact bound to it (below);
  every pact's provider must be under
  `contracts.pacts`. A file importing `testing` is test support and not read.
  Exclusions need a reason. A library that gains a call adds its entry to
  `Libraries` with its kit.
- **Excluded-calls report (`GuardOptions.Report`).** Opt-in: set it to the
  repository-relative path of a committed report, conventionally
  `contracts.ExcludedCallsFile` (`docs/excluded-calls.json`), and `Guard` lists
  every outbound call no pact holds, for the contracts and pacts UI:

  ```go
  func TestEveryCallHasAPact(t *testing.T) {
  	contracts.Guard(t, contracts.GuardOptions{
  		Pacts:    ownPacts(t),
  		Excluded: map[string]string{"internal/probe.Ping": "probes an operator-configured URL"},
  		Report:   contracts.ExcludedCallsFile,
  	})
  }
  ```

  Run `QITS_GOLDEN_UPDATE=true go test ./...` once and commit the file; after
  that a difference from the code fails the test (as does a missing file), and
  the update flag rewrites it. Every run also writes a copy to
  `.qits-reports/excluded-calls.json`. The format (`formatVersion` 1):

  ```json
  {"formatVersion": 1, "repository": "qits-foo-goservice", "guard": "go",
   "excluded": [{"kind": "call-site", "name": "internal/probe.Ping",
                 "reason": "...", "where": ["internal/probe/probe.go"],
                 "count": 3, "stale": false}]}
  ```

  `kind` is `call-site` (an `Excluded` call site), `library` (an `Excluded`
  library use) or `library-exempt` (a used `Libraries` entry with `Exempt`, its
  reason that text). `where` holds the distinct repo-relative files of the call
  expressions, with slashes, sorted (without line numbers, so edits above a call
  do not churn the committed report). `count` is how many call expressions there
  are: for a call site, the `net/http` request-building calls (`NewRequest`,
  `Get`, ...) in the function; for a library, the references to its entry
  points. Multiple calls in one file count each and appear once in `where`. An exclusion that matches nothing in the code is reported with
  `"stale": true`, `where: []` and `count: 0`, and does not fail the test:
  remove it. Entries sort by kind, then name; the file is indented by two with
  a trailing newline. With `Report` empty, `Guard` builds no report.
- **Payloads of published events (`GoldenOptions.PublishedEvents`, `EventPact`,
  `Options.Golden`).** Opt-in; a repository that does not set it keeps its files.
  - *The provider records.* It hands `CheckGoldenMasters` the events its test bus
    got, instead of their names:

    ```go
    func golden() contracts.GoldenOptions {
    	return contracts.GoldenOptions{BaseURL: srv.URL, Setup: setUp, Prepare: bearer,
    		PublishedEvents: func() []contracts.PublishedEvent { // and forgets them
    			var out []contracts.PublishedEvent
    			for _, e := range bus.Take() {
    				out = append(out, contracts.PublishedEvent{Name: e.Name, Payload: e.Payload})
    			}
    			return out
    		}}
    }
    ```

    The payload is read as the bus sends it (keys sorted, null members left out)
    and frozen as an answer is, by the same freezer, so an id in both is the same
    id. Each is a file, `<state slug>/<operationId>.<Event>.json`; a second event
    of one name is `<operationId>.<Event>.2.json`. The index keeps `publishes`,
    the names, says `"payloadsRecorded": true` and gains per operation:

    ```json
    "events": [{"name": "PeerLinked", "file": "two-peers/link.PeerLinked.json",
                "frozen": {"ids": ["$.peerId"], "instants": ["$.at"], "strings": []}}]
    ```

    `frozen` is worked out from the payload, not written by hand. Leave out of
    `PublishedEvents` what is published off the request's thread, as with
    `Published`. An index that records payloads fails without `PublishedEvents`.
  - *The consumer builds its pact.* `GoldenMasters.EventPact` takes `GoldenEvent`s:
    the event, the state and operation that publish it, the payload paths the
    listener reads (`Consumes`, `Exact`, `AnyLength`, `KeepsElements` as in
    `GoldenRow`) and
    `Handle`, which gives the payload to the real listener. The payload holds the
    consumed fields and nothing else. The interaction goes into
    `pacts/<consumer>_<provider>.json`, beside the consumer's calls to that
    provider: `Merge` the two. It is described `<Event> published by
    <operationId>` and carries a `qits-event` reference (`app`, `event`,
    `operationId`), no `qits-call`.
  - *The provider verifies.* It sets `Options.Golden` to the same options, and
    `Verify` sets the state up, sends the recorded request, and holds the payload
    the code just published to the pact, never the recorded one: a field the
    consumer reads that is renamed or gone fails. Without `Options.Golden` such a
    pact fails and says so. A handler of the provider's own in
    `Request.MessageHandlers`, by the interaction's description, comes first.
- **Events no request publishes (`GoldenOptions.Scenarios`, qits-5156).** Opt-in.
  A release step, a certificate's issuance or a deployer's loop publishes off
  any request, so the recording of a request cannot hold it. A provider declares
  a scenario per such recording:

  ```go
  Scenarios: []contracts.EventScenario{{Name: "renewal", Run: func(ctx context.Context) error {
  	return issuer.Renew(ctx, "edge") // the service's own code, as high up as a test drives it
  }}},
  ```

  `Run` drives the service's own publishing code, never a payload built by hand.
  Scenarios need `PublishedEvents`; a name is spelled as an event's (letters,
  digits, `_`, `.`, `-`) and unique. After the states, `CheckGoldenMasters` runs
  each one in a subtest `scenario/<name>`: it drains `PublishedEvents`, runs it,
  drains again, and records what it published as a request's events are
  recorded (sorted by name, frozen by a freezer of its own, compared, or
  rewritten under `QITS_GOLDEN_UPDATE=true`), in
  `events/<scenario>.<Event>.json` (`.2.json` for the second of one name). A
  `Run` error fails. The index gains a last member, written only when there are
  scenarios, so an index without them stays byte for byte:

  ```json
  "scenarios": [{"name": "renewal",
                 "events": [{"name": "CertificateIssued", "file": "events/renewal.CertificateIssued.json",
                             "frozen": {"ids": ["$.certificateId"], "instants": ["$.notAfter"], "strings": []}}]}]
  ```

  Scenarios are sorted by name. One the options declare and the index does not
  record, or the other way round, makes the index stale; the update rewrites it
  and removes the files of a scenario no longer declared. With `FS` (released
  recordings, read-only) a declared scenario is compared with the recording and
  one the index does not record fails; one only the index records is logged and
  not run. A consumer names the scenario instead of the state and operation:

  ```go
  gm.EventPact(t, "qits-foo-goservice", contracts.GoldenEvent{
  	Event: "CertificateIssued", Scenario: "renewal", Listener: "cert-holder",
  	Consumes: []string{"certificateId", "notAfter"}, Handle: handle})
  ```

  Exactly one of `Scenario` or `State` with `OperationID` is set. The
  interaction is described `<Event> published by <scenario>`, its provider state
  is `scenario <name>` (`contracts.ScenarioState`), with no params, and its
  `qits-event` reference holds `scenario` instead of `operationId`. `Verify`
  runs the scenario from `Options.Golden.Scenarios` (no `Setup` or `State` is
  called; the state's handler is a no-op) and holds the payload it published to
  the pact; a scenario no longer declared, or one that did not publish the event,
  fails and says so. With `Options.Operations` set, a scenario's interaction is
  still verified: it is no route.
- **A provider that replays its answers itself (`GoldenOptions.AnswersHeldElsewhere`,
  qits-5244).** Opt-in, for a provider whose golden masters were recorded by
  other freezing rules (random certificates, numbered rows, text answers) and
  whose own test holds them. `CheckGoldenMasters` runs beside that test and
  records the events:

  ```go
  contracts.GoldenOptions{BaseURL: srv.URL, State: setUp, Prepare: bearer,
  	AnswersHeldElsewhere: true, PublishedEvents: take, Scenarios: scenarios}
  ```

  - *Held here:* every interaction the index records is set up, sent and held to
    its status; its `publishes` and `events`, and the `Scenarios`, are compared,
    and written under the update, as without the option. `Operations`, `Verify`
    and `CheckRoles` take the same options.
  - *Held by the provider's own test:* the answer, the recorded response headers
    and the state's params, which are neither compared nor written
    (`VolatileParams` has nothing left to excuse). An answer need not be JSON.
  - *Files:* no answer file is written or removed, also under the update, which
    writes `index.json` and the event files only. A file the index does not name
    fails, and goes with the update, only where an event's payload would be:
    `<state slug>/<operationId>.<Event>.json` of a recorded operation, or
    `events/`. Any other is left to the provider's own test, which has to accept
    the files the index names under `events` and `scenarios`.
  - *Ids:* the freezer still sees the params, then a JSON answer (its
    `listFilteredTo` applied) and the recorded headers, then the events. So an
    event's ids are numbered as without the option, and taking it off later
    changes no event file. They need not be the numbers in the answer's file,
    which other rules gave.
  - *Redirects* are not followed: a recorded `303` is the operation's own.
    Without the option a redirect is followed, as before.
  - It is for a `Dir`; with `FS` it is refused.
- **A message bound to its listener (`GoldenEvent.Listener`).** Opt-in: the
  ConsumerID of the durable listener `Handle` gives the payload to. The
  description gains ` to <listener>` last, after the occurrence:
  `PeerLinked published by link (2) to peer-links`, and the `qits-event`
  reference gains `listener`. Without it the interaction is as before, byte for
  byte.
- **Listener names (`ConsumerPact.ListenerNames`).** `EventsPact` keeps each
  listener's names from `EventsCalls.Listeners` (trimmed, sorted, distinct, or
  just `*`), by ConsumerID; `Merge` joins them. `Guard` reads the `Names` of each
  `eventstream.Listener` literal when it can (`ListenerSite.Names`,
  `NamesKnown`): a `[]string{...}` of string literals and string constants of the
  package, or a package-level variable of the package that is one. A call,
  another package's variable (`certificate.Events`), an `append` or a literal
  without `Names` is not read. Where both are known and differ, as sets, `Guard`
  fails naming the listener, where it is, the code's names and the test's;
  otherwise it takes the test's. A listener whose names neither tells fails. Pass
  the variable the code uses (`certificate.Events`), not a copy of its names:
  where the code cannot be read, nothing holds a copy to it.
- **Every event of a listener has a message pact (qits-5246).** For every durable
  listener (the pacts' `ListenerNames` first, then the code's) and every name it
  subscribes to, `Guard` wants a `Message` in any of `GuardOptions.Pacts` bound
  to it (`Listener` the ConsumerID, `Event` the name), and fails for each name
  without one, naming the listener, the event and `<file>:<line>`. A listener of
  `*` fails too, since its message pacts cannot be listed. When none can be
  written, exclude the listener or the one event, with a reason:

  ```go
  Excluded: map[string]string{
  	"listener:audit":                  "it stores every event as it comes",  // every event of the listener
  	"listener:builds/BuildSuccessful": "its provider records no events yet", // this one
  },
  ```

  A blank reason is refused; a key whose listener the code does not declare, or
  whose event the listener does not subscribe to, fails. These keys are not in
  the excluded-calls report.

  *`Guard` fails after a bump of this library.* Before qits-5246 such a
  name was only logged. Per error, in this order:

  1. The publishing service records the event (its golden masters' `events` or
     `scenarios` name it): build its message with `EventPact`, `Listener` the
     ConsumerID, `Handle` the real listener, `Merge` it with the other calls to
     that service, and run the tests with `QITS_GOLDEN_UPDATE=true` to write the
     pact. A provider the service had no pact with goes under `contracts.pacts`.
     An `EventPact` that is there already and has no `Listener` only gains it.
  2. It does not record it: add `PublishedEvents` or a scenario to its golden
     masters and release it. Until then exclude the one event, the reason naming
     the ticket that does it.
  3. No service on the platform publishes it, or the listener takes every event:
     exclude it, saying so.
- **The listener listing (`ListenerPactsFile`).** Every run, passing or not,
  writes the listeners, their names and those without a message pact to
  `.qits-reports/listener-pacts.json`, a CI report, never committed or compared:

  ```json
  {"formatVersion": 1, "repository": "qits-foo-goservice",
   "listeners": [{"consumerId": "builds", "position": "internal/bus/bus.go:14",
                  "names": ["BuildFailed", "BuildSuccessful"], "namesKnown": true,
                  "missing": ["BuildSuccessful"], "wildcard": false, "excluded": ""}]}
  ```

  Listeners sort by ConsumerID. `position` is where the code declares it (the
  first, repo-relative), `""` when it does not; `namesKnown` is false when
  neither the pacts nor the code tell the names; `missing` is empty for a
  wildcard or an excluded listener, `excluded` its reason. An event excluded on
  its own stays in `missing`.
- **Golden masters (`CheckGoldenMasters`).** `golden-masters/index.json` declares
  every recorded interaction (state, request and its headers, status, response
  headers, answer file, publishes). Each is replayed with the provider's own
  state handlers, the recorded headers set after `Prepare` (a recorded
  `Authorization` replaces the default caller's). The body is sent as the
  consumers' pacts of it have it: `bodyBase64` decoded, a string as text, else
  JSON, with the recorded `contentType` (without one, `application/octet-stream`,
  `text/plain` and `application/json`), each `{param}` expanded, inside longer
  text too; an entry without a body sends no `Content-Type`. The answer is
  frozen as the Java recorders freeze it and compared with the committed file, key order
  aside: UUIDs numbered by first sight (a param that is a UUID keeps the
  number the index gives it), shas, the state's unique tokens as an 8-digit
  hex counter (in values, member names and params), instants (inside text
  too); the `listFilteredTo` array reduced to the state's entries; an empty
  answer is `null`. A UUID in a member name fails. The frozen params must be
  the index's, except `VolatileParams`. The index is the declaration and is
  not rewritten, except for the events each request publishes (below).
  - `Publishes` (a `publishes.Recorder`, see [publishes](#publishes)) records
    the events each request publishes, in a window per request: opened after
    the state is set up and closed once the answer is read, as the Java
    recorders hold it (`PublishedEvents`). The names, sorted and distinct, must
    be the operation's `publishes`. Under `QITS_GOLDEN_UPDATE=true` the index
    in `Dir` is written with them as the Java recorders write it:
    `"publishesRecorded": true` after `provider`, and `"publishes"` last in
    each replayed operation, left out when it published nothing; nothing else
    in the index changes. Without the update, an index that does not record
    publishes yet is stale. With `FS` they are only compared, and only when
    the index records them. `Published` is the older drain form (a function
    returning what was published since its last call), and `PublishedEvents` that
    form with the payloads (below); set one of the three.
  - `Setup` returns a state's params; `State` returns them with the state's
    unique tokens (`GoldenState`) and, optionally, the provider started for it.
    Set one.
  - `Operations` replays only the operations the provider serves; a listed one
    that nothing records fails. Stale files are still judged by every file the
    index names.
  - `FS` reads a golden-masters module (`<module>.FS`) instead of `Dir`, as a
    Go provider replays the Java provider it takes over. It is read-only:
    `QITS_GOLDEN_UPDATE=true` writes nothing, a difference fails with the diff,
    no file is stale, and `contracts.golden-masters` need not be declared.

  ```go
  contracts.CheckGoldenMasters(t, contracts.GoldenOptions{
  	FS: javagm.FS, State: setUp, Prepare: bearer, Publishes: recorder,
  	Operations: []string{"getWork", "createWork"}, VolatileParams: []string{"mergedSha"},
  })
  ```
- **OpenAPI (`CheckOpenAPI`, `apidocs`).** Every documented operation is routed,
  every route with a method is documented, and every operation has an
  operationId.
- **CLI commands (`CheckOpenAPI`).** Checks the operations with `x-qits-action`
  and holds them to `docs/actions.lock.json`: see [actions](#actions).
- **Who may call an operation.** Every operation of `docs/openapi.yml` says it in
  one of three ways:

  ```yaml
  security:                       # one of these roles
    - SecurityScheme: [qits:admin, qits:agent]
  x-qits-open: The login page reads it.          # no sign-in; the reason
  x-qits-any-caller: It answers the caller's own data.   # any valid token; the reason
  ```

  The scopes of every scheme count, whatever its name, and a `security` at the
  top of the document counts for the operations without their own. Roles in a
  description do not count. `qits:system` need not be named: `auth.Validator`
  admits it to every API.

  A route without a method (`mux.Handle("/git/", ...)`) is declared at the top
  level of the document, under its exact pattern, with each method it serves:

  ```yaml
  x-qits-subtrees:
    /git/:
      get:
        operationId: gitRead
        security: [{ SecurityScheme: [qits:admin, qits:agent] }]
    /foo/q/:
      get: { operationId: probes, x-qits-open: Health and the API document. }
  ```

  A single path (`/system/targets/socket`) may stand under `paths` instead.
  `CheckOpenAPI` reports what is not declared.
- **Roles (`CheckRoles`).** Holds these roles to the running service. Give it an
  environment of its own, as for the golden masters.
  - Refusals, for every operation: no token answers `401`. A valid token
    without its roles answers `403`, also when it holds every other role the
    platform or the document names, so a role the document misses is found. That
    role's call does run the handler, with the path params `x` and no body.
  - Allowed roles: each named role alone sends the operation's recorded
    golden-master request, and must not be refused. An operation without a
    recording is listed as not tried.
  - `Exceptions` states finer rules, with a reason, by operation and caller:

    ```go
    Exceptions: map[string]string{
    	"archiveRepository qits:desk": "a desk acts only in its own project",
    	"createRepository":            "only the client of qits-projects may call it", // every caller
    },
    ```

    One that excuses nothing is a finding.
  - `Authorization` returns the whole header, so a service that judges its own
    credentials can return `Basic ...`.
- **Role findings fail the test**, of both checks. They are also in
  `.qits-reports/roles/` (`openapi.txt`, `calls.txt`), with the notes, because
  `go test` hides the log of a test that passes.
  `contracts.RoleFindingsFail = false` makes them warnings, while a service is
  brought in line.
- **pact-go v2.9.1** and the ci-slot image both pin libpact_ffi 0.5.12.
- **libpact_ffi.** The package links it, so its tests need it, and a C
  compiler: the ci-slot image and the agents' workspace image have both.
  Elsewhere download
  `pact_ffi-x86_64-unknown-linux-gnu.tar.xz` of
  [pact_ffi-v0.5.12](https://github.com/pact-foundation/pact-reference/releases/tag/pact_ffi-v0.5.12)
  and run with `CGO_LDFLAGS=-L<dir> LD_LIBRARY_PATH=<dir>`.

## actions

`x-qits-action` on an operation of `docs/openapi.yml` makes the operation a
command of the qits CLI, and so an entry of its TUI and a tool of its MCP
server. An operation without it is in none of them. `actions.ReadActions(doc)`
reads the commands from the document (YAML or JSON), with everything a client
needs to build them.

### The format

```yaml
x-qits-action:
  version: 1
  command: parts list
  summary: List the parts of a shelf
  notes: ["A shelf nobody knows is HTTP 404."]
  examples: [qits parts list lab --limit 5]
  args:
    shelfId: { option: --shelf, position: 1, completes: shelves list }
    limit: {}
    bodies: { default: false }
    repo: { fixed: parts }
  timeout: 150s
  output:
    rows: items
    columns: [id, owner.name, tags]
    warn: { truncated: There are more parts. }
```

An operation that is several commands holds a list of these. Only `command` is
required.

| Field | Type | Meaning |
| --- | --- | --- |
| `version` | integer | The version of the format this command needs; 1 when left out. `values` and `blank` need 2. A client leaves out a command of a version it does not know, and only that one. So state 2 only where it is needed. |
| `command` | string | The command's words without `qits`: lower-case letters, digits and hyphens. |
| `summary` | string | One line for the help. Left out, the operation's `summary`. |
| `notes` | list of strings | More lines for the help. |
| `examples` | list of strings | Whole command lines that call this command. Show another command in `notes`. |
| `args` | map | The parameters and body fields the command sends; see below. |
| `stdin` | string | `body`: stdin is the JSON body, and empty stdin prints its schema. `body.<field>`: stdin is the text of that field, one trailing line break cut; empty stdin is refused. |
| `exactlyOne` | list of keys of `args` | The caller must give exactly one of these. |
| `confirm` | string | A question to answer before the call. `--yes` skips it. Such a command is no MCP tool. |
| `timeout` | duration, `620s` | How long to wait for the answer, when the client's default is too short. |
| `output.rows` | path | The list in the answer that holds the table's rows. Left out, the answer itself: a list, or one object. |
| `output.columns` | list of paths | The table's columns, as paths in a row. Left out (and no `output.text`), the command always prints JSON. |
| `output.text` | path | A text field of the answer, printed as it is, after the columns. |
| `output.warn` | map of path to string | A text for stderr when that boolean field of the answer is true. |

A key of `args` is a parameter's name, or `body.` and the path of a body field
(`body.owner.name`). An argument with no fields (`limit: {}`) is the option
`--limit`; `dryRun` is `--dry-run`. Only what `args` or `stdin` names can be
sent, and everything the operation requires must be there.

| Field of an argument | Type | Meaning |
| --- | --- | --- |
| `option` | string | The option's name, with `--`. Left out, it is made from the last part of the key, unless `position` is given. |
| `position` | integer | The place among the words after the command, from 1. With `option` as well, the caller may use either. |
| `required` | boolean | Required here, although optional in the document. |
| `default` | text, number or boolean | Sent when the option is not given. For a default that is not the service's own. |
| `fixed` | text, number or boolean | Always sent. The argument is no option. |
| `negate` | boolean | The switch sends `false`. Its default name is `--no-<name>`, and then `--<name>` sends `true`. |
| `words` | boolean | The last position takes all remaining words, joined by spaces. |
| `label` | string | The name of the position in the help (`<lease id>`) and, with hyphens for spaces, as an argument of the MCP tool. Left out, it is made from the key. Set it where the Java CLI has another name. |
| `completes` | string | A command that lists the values, in its first column (or `column`). It may belong to another service (`projects list`). An option both commands have, such as `--project`, is passed on; it needs no other argument. |
| `column` | string | The heading of the column in `completes`'s table to take values from (such as `SUBJECT` from `users subjects`), when it is not the first column. Needs `completes`. |
| `values` | map of word to value | Words the caller may give in place of a value, in any case, and what each sends: `{ none: null }` on a number, `{ "on": true, "off": false }` on a boolean. Every other value stays as it was. A boolean with `values` is no switch: it takes one of the words, `true` or `false`. The schema must allow each value, and `null` only goes into a body: `type: [integer, "null"]`. Since version 2. |
| `blank` | boolean | A blank text is sent as it is. Left out, a blank option counts as not given. For a text that a blank clears. Since version 2. |

What a client takes from the rest of the document, so the format does not say it:

- A `GET` reads, every other method writes.
- A boolean is a switch. A list repeats, and its value is split at commas. An
  `enum` completes. The client takes its values in any case, sends them as the
  document spells them, and refuses others: list all the service takes.
- The help of an option is the description of the parameter or field.
- The client refuses a number below the schema's `minimum` or above its
  `maximum` (`arg.Value().Range()`), and one that an `int32` cannot hold.
- The client refuses a call that gives the body fewer fields than the
  `minProperties` of its schema. So `minProperties: 1` on the body of a change
  refuses one that changes nothing. The service must refuse it too: an older client
  sends it.
- Options may stand before, between and after the words of the command. After
  `--`, everything is a word.
- The media type of the body is the one the document names: a merge patch for a
  `PATCH` that has one, else JSON. An optional body is
  sent only when one of its fields is.
- In a table, a list of texts is joined, and a list of objects is its length. A
  text shows its first line.
- `-o json` prints the answer as it is.

`--help`, `--version`, `--output` and `--yes` belong to the client. So do `-h`,
`-V` and `-o`. A command may have a
`--version` of its own (`deployments rollback --version 2026.1204.1`): then only
`-V` prints the client's version there.

`Action.Parse` reads the words of a command line by these rules, and
`Action.Missing` says what they do not give.

### Help of a group

The words before a command's last one are its groups: `targets docker ps` is in
`targets` and in `targets docker`. State their help at the top level of the
document. `actions.ReadActionGroups(doc)` reads it:

```yaml
x-qits-action-groups:
  targets: { summary: The machines that run containers }
  targets docker:
    summary: Docker on one target
    notes: ["Every command here needs qits:admin."]
```

Both fields may be left out, but not together. A group needs no entry.

Several services may share a group, for example `artifacts`. The client goes
through the services in the order of their names. The first summary wins, and
the notes of all are shown, each text once. A service that only adds commands to
the group of another one states no summary.

**A command that does not fit stays hand-written.** A field is added only when
several commands need it. An older client skips a field it does not know, so a
field that must not be skipped raises `version`, and the check wants that version
stated where the field is used. A client leaves out a command it cannot build
(`Action.Problems`). A command that is new in version 2 is therefore unknown to
an older CLI, never wrong in it. One that an older CLI has written in Go stays as
it is there, since that wins.

### The check

`contracts.CheckOpenAPI` fails when

- two operations claim one command, or two arguments one option or position;
- a field, argument, column, `rows`, `text` or `warn` does not exist, or has a
  type that does not fit;
- something the operation requires is not sent;
- an argument has no description, a command no summary, or its operation no roles;
- an entry of `x-qits-action-groups` has an unknown field, neither summary nor
  notes, or no command of this document in it;
- an example does not work, see below;
- no golden master records a success (a status below 400) of the operation;
- `completes` names a command of this document that cannot list the values. A command of another service is checked by the CLI, which reads all documents;
- `docs/actions.lock.json` is out of date, or a change breaks callers.

A document without `x-qits-action` needs none of this.

**Examples.** An example calls `qits <command>` with options and positions the
command has, gives what is required, and each value fits: a switch takes none, a
number is in its range, and an `enum` has the value (in any case). Pipes,
redirections and other commands may stand around it. `</dev/null` shows the
schema of a JSON body, so nothing else is required then. A text for stdin must
come from a pipe or a file. `<repo>` stands for any text.

### docs/actions.lock.json

It records each command with its options, their types and what is required.
`QITS_GOLDEN_UPDATE=true` writes it; commit it with the change.

The committed file is the earlier state. The check compares it with the
document and refuses a break, also under `QITS_GOLDEN_UPDATE=true`. So it needs
no token and no Git history. A break is: a command, option or position that is
gone or renamed, an option that is newly required, a switch that now takes a
value or the reverse, a list that no longer repeats, a changed `stdin`, or a new
`exactlyOne`.

State an intended break at the top level of the document, for a whole command or
for one option, then write the file again:

```yaml
x-qits-action-breaks:
  parts list --limit: The service answers every part now (owner, 2026-12-22).
  parts show: Replaced by parts details.
```

Remove the statement after the release that carries it: while it stands, it
allows the same break again. To rename a command that was never released, restore
the file from `main` and write it again.

The check cannot see a lock file that somebody deleted or edited by hand. That
shows in the review of its diff only.

## openapigen

`docs/openapi.yml` is the source of a Go service's API. `openapigen` generates `internal/apigen`
from it: the types, an opaque type per string enum, and per tag an interface and the function that
registers its operations. An undocumented status, enum value, field or parameter does not compile,
nor does a missing operation. A required field that is left out compiles, and `check` refuses it. `openapigen/doc.go` says what a schema and an operation become.

At the service's root, `<module path>` being this module's:

```sh
go run <module path>/openapigen generate   # after editing the document; commit the result
go run <module path>/openapigen check      # what the release gate runs
```

A service registers what is generated, and keeps its roles beside it:

```go
gate := apicall.Roles(validator.Middleware, map[apicall.Operation][]string{
	apigen.OpListThings: {auth.RoleAdmin, auth.RoleAgent},
})
apigen.RegisterThings(mux, handlers, gate, failed) // failed is the body of a 500
```

- `failed` may return nil: the 500 then has no body.
- An operation that the handler of a subtree tells apart itself (the wire protocol of a registry) has
  `x-qits-in-subtree: <reason>`. Nothing is generated for it. Its subtree is under `x-qits-subtrees`,
  is registered by hand, and is an exception in `openapigen.yaml`.
- An operation without roles panics when it is registered. `apicall.Open` is the gate of
  operations anybody may call.
- A stored string becomes an enum by its `Parse` function. A value the document lacks is an error,
  so it goes into the document before anything stores it.
- `answer.With(name, value)` sets a header. Headers are not held to the document.
- What a gate or a middleware answers itself (401, 403) is not held to it either.

### How calls are read and answers written

A service states this once, to its `Register` functions. Nothing stated is right for a new service:

```go
var wire = apicall.Options{NoNewline: true}

apigen.RegisterThings(mux, handlers, gate, failed, wire)
```

| Option | Without it | With it |
|---|---|---|
| `LooseParameters` | `?limit=` is given and empty: an error (`apicall.ErrEmpty`), never "not given". Spaces are not stripped. | A parameter that is no string loses the spaces around it, and an empty one counts as not given. |
| `ShortBooleans` | A boolean is `true` or `false`, in any case; `1`, `t` and any other word is an error. | `1` and `t` are true, `0` and `f` are false too. Only for a service that took them before its API was generated. |
| `TextAfterBody` | A body that goes on after its JSON is an error. | Its first JSON value is taken, and the rest is left unread. |
| `NoNewline` | An answer ends with a newline. | It ends with its JSON. |
| `PlainHTML` | `<`, `>` and `&` are written as `\u003c`, `\u003e` and `\u0026`. | They are written as they are. |
| `ContentLength` | A large answer goes out in chunks, without its length. | Every answer with a body states its length. |

A string parameter is never an error; `call.HasName()` says whether an empty one was given.

### A body that is there only sometimes

The document gives the status its body, and says beside it when there is none:

```yaml
"400":
  description: The body is no request
  x-qits-empty: The body is no JSON
  content:
    application/json:
      schema: { $ref: "#/components/schemas/Problem" }
```

`CreateThing400(body)` and `CreateThing400Empty()` are then its two answers. A status that never has
a body has no `content`, and needs no mark.

### In the release recipe

`check` includes `diff` and needs no setup in the repository: it passes where there is no `go.mod`.
Run it on the fold, at the repository's root, **before anything is compiled or tested**. Stale code
still compiles, so no later step finds it. Do not generate in the recipe: that would hide the
difference instead of refusing it.

The recipe owns the list of the repositories that are left out, a map from repository to reason, and
reads it before it runs anything of this module: a listed repository may name a version without
`openapigen`. So may one without a document, which has nothing generated.

```sh
# <file>: "qits-example-goservice: it is replaced by qits-other-goservice", a line each
go run <module path>/openapigen check -left-out <file>
```

The version is the one the service's `go.mod` names, as another may generate other code. `check`
reads the list too, by the last part of the module path. No repository can leave itself out.

Routes that are no operation (health, the served document, web sockets, proxies) stand in the
service's `openapigen.yaml`, each with a reason. `check` refuses any other route registered by
hand, by type and not by name. What it does not see:

- a handler that tells paths apart itself behind one route, or without a mux;
- a route that a library registers;
- files of another build tag or system, and nested modules.

A property added to the document does not break a struct literal: Go leaves the new field out, and
the answer has it as null, `false` or `""`. So `check` refuses a literal of a generated struct, in
any code that a program of the repository imports, that does not name every required property, one
that may be null included. Write a deliberate zero value out: `Declined: nil`. An empty literal
returned beside an error passes, as it is no answer. What it does not see:

- `var x apigen.Thing` or `new(apigen.Thing)` whose fields are assigned one by one, and a struct
  that is decoded;
- an optional property that is left out, as it may be;
- a value that is wrong. The field is named, no more.

The compiler itself holds two forms to every field: a literal without keys, and a conversion from a
struct of the service's own, `apigen.Thing(row)`. The conversion is the better one where such a
struct exists anyway.

### Stored words that become an enum

A stored word that the document's enum lacks is a 500 when it is read. `apicall.Stored(apigen.ParseState,
row.State)` turns one into the enum's value and logs the word and the enum when it cannot
(`apicall.StoredOrNil` for a pointer). `check` finds such a word before that: it follows each text
that becomes an enum back through the Go code, the queries and the migrations, and refuses a word the
enum lacks. A word that never gets there is an exception with a reason, `words:` in `openapigen.yaml`.

```sh
go run <module path>/openapigen words   # each such text, and how far it could be followed
```

A CHECK on the column proves the most: it holds for old rows and for every writer. `openapigen/doc.go`
says what the check follows and what it cannot see.

### Technical ids in answers

An answer names a project, repository, work item, idea, release request, target, application or
environment by its readable id, not by its UUID (qits-4866). `check` fails for each field that does
otherwise: answer the readable id only, or except the field.

```sh
go run <module path>/openapigen ids   # this part alone, also in a repository that is left out
```

A field that keeps its technical id is named in the service's `openapigen.yaml`, as the finding
names it. An entry without a reason fails, and so does one that is no finding any more:

```yaml
technicalIds:
  - field: Lease.targetId
    reason: other services store it, and a target's name can be used again
```

The check decides statically from the document: the field's name, format and description, and what
lies beside it. `openapigen/doc.go` has the rules, and what it cannot see. In particular, it cannot
detect a technical id embedded inside an address, path, URL or label (even if mentioned in prose,
unless the field's own name ends with a named thing), because it does not inspect runtime values. A
field that is reported wrongly gets a description that opens with what it is ("The work item's
qualified id"); a bare field whose name ends with a named thing (such as `project`) gets one that
says UUID.

## docker

The Go port of the docker driver in qits-containers-javalib, for the system
runner (qits-4294). It holds what the runner and its toolkit use, no more:
`VolumeClassifier`, `InteractiveArgv`, `ComposeArgv` and the builders only
qits-bootstrap-cli or qits-platform-access call come with their own ports.
`docker/doc.go` maps every Java name to its Go one.

- **Argv** (`Argv{Binary: "docker"}`) renders command lines as pure
  functions, element for element as the Java builders do, so the Go runner
  issues the same commands. A value that reaches an element is belted: a
  refusal is a `*RefusedError` (`errors.Is(err, docker.ErrRefused)`) with the
  Java message, and no argv. `Run`/`Create` take a `ContainerSpec`, a
  `LabelNamespace`, a `LifecyclePolicy` and `CreateOptions` (socket group,
  volume views, user namespaces); a `VolumeSpec` can be a directory of the host,
  only below `/srv`; `HostRun` renders a `HostRunSpec`; `Exec` is
  the runner's exec relay. The tests assert every argv whole.
- **Processes**: `Run` (merged output, bounded tail), `Stream` (each line to a
  callback, nothing kept) and `RunSeparate` (stdout from its head up to a cap,
  stderr's bounded tail) use `os/exec`, never a shell. Every call takes a
  deadline; on it the child's process group is killed and reaped. A cancelled
  context is Java's interrupt. `timeouts.go` holds the deadlines and bounds.
- **Driver**: `NewDriver(binary, ns, socketGroup, opts...)` is the
  `ContainersDriver` subset the runner calls (start, stop, remove, logs tail,
  ensure and remove a volume). `WithRunner` injects the process seam for tests;
  `WithDockerConfigDir` hands `DOCKER_CONFIG` to the child when the directory
  holds a `config.json`. `DockerSocketGroup` reads the gid of the host socket
  once.
- **Reads**: `ReadDiskUsage`, `ReadVolumeUsage`, `ReadImages`,
  `ReadVolumeDetail` and the build-cache readers parse docker's answers;
  `WhyKeep`/`RemovalOf` are the image keep rules.

## workspacefill

Shared paths and embedded scripts for hardlinking git repositories from the
node's git mirror (`Mirror`, `<Root>/mirror/githost`) under
`Root` (`/srv/qits/qits-workspaces/node-work`):

- **Workspaces (`qits-5400`, `qits-5999`)**: `Workspaces` (`<Root>/workspaces`),
  `Directory(workspace)`, and `Command(workspace, gitBase, projects)` (runs
  `fill.sh` in `bash` as the non-root workspace user, writing `CACHEDIR.TAG`
  and exiting `NotInMirror` (3) or `Busy` (4)).
- **Releases (`qits-5405`)**: `Releases` (`<Root>/releases`),
  `ReleaseDirectory(workKey)`, `BareScript()`, and
  `BareCommand(project, repo, dest, owner)` (runs POSIX `/bin/sh` `bare.sh`).
  `bare.sh` resolves the mirror at
  `${QITS_FILL_MIRROR:-${QITS_FILL_ROOT:-Root}/mirror/githost}`, uses a
  temporary `GIT_CONFIG_GLOBAL` (`safe.directory = *`, `gc.auto = 0`,
  `maintenance.auto = false`) removed on exit, verifies `$mirror/$project/$repo.git/objects`
  and `HEAD^{commit}` (exiting `NotInMirror` (3) when absent, empty, or
  incomplete so the caller falls back to githost), guards against concurrent
  mirror repacks with up to 5 retries and `*.lock`/`tmp_*` cleanup under
  `objects/`, strips `remote.origin` and `objects/info/alternates`, and when
  `owner` is given chowns only directories, symlinks, and `-links 1` entries
  so mirror packfile inodes are never mutated.

## Release

`.config/qits/release.yml` names the `go-library` recipe, which this repository
carries in `.config/qits/release-archetypes/go-library.yml` until qits-ci
packages it (qits-3112). It is QA only: `go vet`, then `gotestsum` with JUnit to
`.qits-reports/go-unit.xml` and coverage to `.qits-reports/go-cover.out`.
Publishing waits for `qits artifacts publish go --if-changed` (qits-3108,
qits-3109). Go versions are the calver mapped to `v0.YYYYMMDD.HMMSS`
(`2026.1204.81632` → `v0.20261204.81632`).

## entitydocs

For tests only, and without CGO. It writes the two entity docs a Java service
publishes in `@contracts/<application>`, from the Go service's own schema:

- `CheckDiagrams`: `docs/database/<unit>.md`, one Mermaid ER diagram per
  database, in the format of `qits database diagram` (its header marks the file
  as generated, so `qits contract-docs --database` bundles it with an index).
- `CheckExposure`: `docs/entities.json`, the entity exposure map
  (formatVersion 3, as qits-arch-rules' EntityExposure writes it, with
  `backedUp` and `backupExcludedReason` per table). Every table is marked:
  `Domain(<operationIds>...)`, optionally `.Through(<DTO types>...)`,
  `Technical(<reason>)`, `Projection("<application>:<Entity>")` or
  `KnownGap("<work item>")`, and optionally `.NotBackedUp(<reason>)` to exclude
  the table's row data from backups. A table with no marking, a marking with no
  table, an operationId that `docs/openapi.yml` does not have, a `NotBackedUp`
  marking without a reason, or a foreign key from a backed-up table to a
  `NotBackedUp` table fails the test, also in update mode.

Each check applies the unit's `V<NNNN>__<name>.sql` migrations to an empty
schema of the test process's database (`pgtest.DSN(t)`) and reads the tables
back. The sqlc config entry whose `schema` is the same directory gives the
models: a table's model type (`<import path>.<Type>`) names the entity. A
committed file that differs fails the test; `QITS_GOLDEN_UPDATE=true` rewrites
it.

Adopt it in the test package that runs `pgtest.Run`, with these two test names:
qits-ci's entity-diagram and entity-exposure automations run exactly
`TestEntityDiagram` and `TestEntityExposure` in update mode.

```go
var entityDocs = entitydocs.Options{
	Units: []entitydocs.Unit{{Name: "things", Schema: "migrations"}},
	Tables: map[string]entitydocs.Marking{
		"thing":   entitydocs.Domain("getThing", "listThings"),
		"project": entitydocs.Projection("qits-projects:Project"),
	},
}

func TestEntityDiagram(t *testing.T) {
	o := entityDocs
	o.DSN = pgtest.DSN(t)
	entitydocs.CheckDiagrams(t, o)
}

func TestEntityExposure(t *testing.T) {
	o := entityDocs
	o.DSN = pgtest.DSN(t)
	entitydocs.CheckExposure(t, o)
}
```

Then declare both in `.config/qits/release.yml`, as a Java service does (they
need `golden-masters:` declared too):

```yaml
contracts:
  entities: docs/entities.json
  database: docs/database/
```
Release path verified 2026-12-16 (qits-3993).
