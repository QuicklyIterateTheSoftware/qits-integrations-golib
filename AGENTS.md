# AGENTS.md: qits-integrations-golib

The Go platform library. Read README.md for what each package does; this file
is the rules for changing it.

## Build

    go vet ./... && go test ./...

The `go` directive in `go.mod` follows the platform's ci-slot Go: raise it when
the ci-slot image moves, never above it. `contracts` links libpact_ffi 0.5.x;
README.md says how to get it outside the ci-slot image.

The postgres tests in `db/`, `entitydocs/` and `pgtest/` use pgtest's shared
embedded Postgres (one server for all three package processes); they need
`QITS_DOMAIN` and a credential for qits-mirror (README.md, "pgtest"), or
`QITS_PGTEST_DSN` naming a Postgres to use instead (a superuser `postgres://`
URL; pgtest then starts nothing). No test skips because of its environment: a
test runs or fails (owner ruling).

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
  (tests only, in `pgtest`), hashicorp/yamux (`publicclaim`, the version
  qits-public-service uses). Keep pact-go on the libpact_ffi minor the ci-slot
  image installs (0.5.x). Dependency bumps move internal modules only, never third-party
  ones (owner ruling); a third-party upgrade is a deliberate, separate change.
- **Behaviour follows the Java libraries**, not their structure:
  qits-integrations-quarkus-javalib (auth, http, environment, telemetry, trust,
  db, id cores) and qits-eventstream-javalib's causation header. When a
  contract there changes, change it here too.
- **Identity comes from the bearer, never from request headers.** Never read or
  propagate `X-Qits-User` or `X-Qits-Roles` (qits-3699).
- **The bearer goes only to platform hosts** (`BearerAllowed`: https under
  `qits.$QITS_DOMAIN`, exactly `https://nodes.$QITS_DOMAIN` (qits-5014), plus
  explicit `AllowedHosts` origins), never to a name below `nodes.$QITS_DOMAIN`
  (a node, or what it serves), listed or not, and never across a redirect to
  another host. Check before fetching a token, also on a retry.
  `bearerhost.go` is copied in httpx, telemetry, trust, tlscert and toggles; edit all five
  (`bearerhost_test.go` holds them equal). `pgtest/pgtest.go` is copied as
  `db/pgtest_test.go` and `entitydocs/pgtest_test.go` (`pgtestcopy_test.go`
  holds them equal). `origin.go`
  (the origin rule) is copied in auth and cors (`origin_test.go`).
  **A public host is never the platform's** (`isPublicHost`, qits-5005): the
  function is the same in `bearerhost.go` and `origin.go` (`publichost_test.go`)
  and decides as qits-integrations-quarkus-javalib's `PublicHosts` does.
  `testdata/public-hosts.tsv` is the same file in both repositories; change both.
  `chainseam.go` (the context key where httpx leaves the chain rule for
  auth, qits-3430) is copied in httpx and auth (`chainseam_test.go`).
  `callergone.go` (whether a request's caller has gone, qits-4800) is copied
  in httpx and auth (`callergone_test.go`).
  `cgroupmem/read.go` is copied as `telemetry/cgroupread.go`, the reader
  behind `container.cpu.time` (`cgroupreadcopy_test.go`, qits-3830). Telemetry
  exports no `container.memory.*`: qits-system-goservice does, with
  `container.id` (qits-4241).
  `actions/actions.go` is copied as `contracts/actions.go`
  (`actionscopy_test.go`, qits-4466).
- **`pgtest.Version` follows the Java services' embedded Postgres**
  (`zonky.postgres-binaries.version` in their poms).
- **pgtest's server is shared between processes.** A test names every role or
  database it makes on it uniquely to its process (`pgtestProc`, or
  `pgtest.Database`), and never assumes `DSN` is the `postgres` database.
  Changing the server's files or start parameters bumps `protocol`.
- **No secret in an error or log line**: no token, client secret, key, or
  database URL with its password. Print `Redact`ed or `Redacted()` URLs, and
  never wrap a `url.Error` from parsing a secret-bearing URL.
- **Only idp's own refusal is a 401** (qits-5110). An error, a proxy's answer
  or a refusal of the service's own client is no verdict about the caller: 503,
  not cached, and never a reason to let a request through. README.md, "auth",
  lists the answers; change it, `auth/idpcall.go` and `auth/idpanswers_test.go`
  together.
- **`qits:system` passes every role check** (owner ruling, qits-3092).
- **Patience is only for "not there yet".** `db.Retryable` admits SQLState
  class 08, 57P03 and connection failures. Widening it makes a wrong password
  or a bad query hang for 14 s.
- **The migrator keeps its own history** (`schema_migrations`, sha256 per
  file). No Flyway compatibility: a Go service never reuses a Java service's
  database (owner ruling). File names are `V<4 digits>__<name>.sql`,
  zero-padded, `V0001` to `V9999` (owner ruling: sqlc reads the folder in name
  order, and CI looks for the naming). `V0001` is version 1 in the history. Never edit an applied migration; add a new V file.
- **Contract tooling is the platform's, here.** A Go service declares its
  contracts and calls `contracts`; it keeps no contract logic. Behaviour
  follows the Java tooling (qits-pact-consumer, the githost recorders'
  Freezer, OpenApiSchemaExportTest, the call-guard tests): pact file names,
  `comments.references`, normalisation, the freeze rules, `QITS_GOLDEN_UPDATE`.
  A library call gets a kit here (`kits.go`), a probe in the library that
  runs its real request code, and an entry in `Libraries` (`guard.go`).
- **Recorded payloads are additive.** `events` and `payloadsRecorded` in the
  golden-masters index (qits-5152) are Go-only for now: the Java and JS readers
  ignore them. Keep `formatVersion` 1 and `publishes` a list of names, which
  qits-maintenance reads. A message pact is verified against what the provider
  publishes in the test, never against its recording.
- **`x-qits-action` stays small.** A field needs several commands that use it;
  a single odd command stays hand-written in the CLI. Change the reader, the
  check, the lock file and the README section "actions" together.
- **`entitydocs` writes the Java formats.** `docs/database/*.md` follows
  MermaidEntityDiagramFormat (qits-platform-access-monorepo) and keeps its
  header prefix, which contract-docs and qits-maintenance look for;
  `docs/entities.json` follows qits-arch-rules' EntityExposure, formatVersion 3
  (adding `backedUp` and `backupExcludedReason` per table).
  Change them together. The test names `TestEntityDiagram` and
  `TestEntityExposure` are qits-ci's automation contract.
- **`live` frames have no `event:` and no `id:`.** `@qits/angular`'s event source
  passes on unnamed frames only, and would send an id back as `Last-Event-ID`.
  The frames are read by services of other versions and by the web app: add
  fields and kinds, change none. A frame reaches a subscriber only through its
  `Sees`, the state's too.
- **`contracts` is test-only; `apidocs` is not.** `contracts` links pact-go
  (CGO); never import it from code a binary links. Serving belongs in `apidocs`.
- **The pact report is per interaction.** `contracts` verifies each
  interaction alone, filtered by `^<quoted description>$`, and writes
  `go-<provider>.json` in Pact-JVM's report shape. Keep that shape in step with
  PactGoVerificationReportParser in qits-platform-access-monorepo.
- **Every service gets its metrics from `telemetry.Setup` and `httpx`**, with
  no call of its own (runtime, process, container cgroup v2, `otel.sdk.*`,
  HTTP server and client). Names follow the semantic conventions where they
  have one; README.md lists them. Keep `metrics_test.go` decoding a real
  OTLP export, so a renamed or lost series fails the build. The SDK's own
  metrics bind to the global meter provider when a provider or exporter is
  built, so `Setup` makes the meter provider global before the trace and log
  providers.
- **`traceparent` passes through without telemetry.** `httpx` uses its own W3C
  propagator, not otel's global one, which is a no-op until `telemetry.Setup`.

## Release

QA only for now: `.config/qits/release-archetypes/go-library.yml` (vet,
gotestsum JUnit to `.qits-reports/go-*.xml`, coverprofile to
`.qits-reports/go-cover.out`). Publishing comes with qits-3108/qits-3109; the
packaged recipe with qits-3112.
