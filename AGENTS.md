# AGENTS.md: qits-integrations-golib

The Go platform library. Read README.md for what each package does; this file
is the rules for changing it.

## Build

    go vet ./... && go test ./...

The `go` directive in `go.mod` follows the platform's ci-slot Go: raise it when
the ci-slot image moves, never above it. `contracts` links libpact_ffi 0.5.x;
README.md says how to get it outside the ci-slot image.

The postgres tests in `db/` and `pgtest/` start an embedded Postgres; they need
`QITS_DOMAIN` and a credential for qits-mirror (README.md, "pgtest"). No test
skips because of its environment: a test runs or fails (owner ruling).

## Rules (the traps are load-bearing)

- **The domain is written once.** The module path is
  `qits.<QITS_DOMAIN>/qits-integrations-golib`, and the `module` line is the only
  place the domain appears. So a package never imports another package of this
  module (use a small interface instead, as `httpx.TokenSource`,
  `telemetry.TokenSource` and `trust.TokenSource` do), tests are in-package,
  and addresses are built from `QITS_DOMAIN` at run time. `modulepath_test.go`
  fails on any other occurrence, docs included.
- **Std lib first.** Third-party only where it earns its place: pgx, otel-go,
  golang-jwt, pact-go (owner ruling: the official pact-go), fergusstrange/embedded-postgres
  (tests only, in `pgtest`). Keep pact-go on the libpact_ffi minor the ci-slot
  image installs (0.5.x). Dependency bumps move internal modules only, never third-party
  ones (owner ruling); a third-party upgrade is a deliberate, separate change.
- **Behaviour follows the Java libraries**, not their structure:
  qits-integrations-quarkus-javalib (auth, http, environment, telemetry, trust,
  db, id cores) and qits-eventstream-javalib's causation header. When a
  contract there changes, change it here too.
- **The X-Qits-User headers never authorize.** Decide on the bearer.
- **The bearer goes only to platform hosts** (`BearerAllowed`: https under
  `qits.$QITS_DOMAIN`, plus explicit `AllowedHosts` origins), and never across
  a redirect to another host. Check before fetching a token, also on a retry.
  `bearerhost.go` is copied in httpx, telemetry and trust; edit all three
  (`bearerhost_test.go` holds them equal). `pgtest/pgtest.go` is copied as
  `db/pgtest_test.go` (`pgtestcopy_test.go` holds them equal).
- **`pgtest.Version` follows the Java services' embedded Postgres**
  (`zonky.postgres-binaries.version` in their poms).
- **No secret in an error or log line**: no token, client secret, key, or
  database URL with its password. Print `Redact`ed or `Redacted()` URLs, and
  never wrap a `url.Error` from parsing a secret-bearing URL.
- **`qits:system` passes every role check** (owner ruling, qits-3092).
- **Patience is only for "not there yet".** `db.Retryable` admits SQLState
  class 08, 57P03 and connection failures. Widening it makes a wrong password
  or a bad query hang for 14 s.
- **The migrator keeps its own history** (`schema_migrations`, sha256 per
  file). No Flyway compatibility: a Go service never reuses a Java service's
  database (owner ruling). File names are `V<4 digits>__<name>.sql`,
  zero-padded, `V0001` to `V9999` (owner ruling: sqlc reads the folder in name
  order, and CI looks for the naming). `V0001` is version 1 in the history. Never edit an applied migration; add a new V file.
- **The pact report is per interaction.** `contracts` verifies each
  interaction alone, filtered by `^<quoted description>$`, and writes
  `go-<provider>.json` in Pact-JVM's report shape. Keep that shape in step with
  PactGoVerificationReportParser in qits-platform-access-monorepo.
- **`traceparent` passes through without telemetry.** `httpx` uses its own W3C
  propagator, not otel's global one, which is a no-op until `telemetry.Setup`.

## Release

QA only for now: `.config/qits/release-archetypes/go-library.yml` (vet,
gotestsum JUnit to `.qits-reports/go-*.xml`, coverprofile to
`.qits-reports/go-cover.out`). Publishing comes with qits-3108/qits-3109; the
packaged recipe with qits-3112.
