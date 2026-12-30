// Package golib is the root of qits-integrations-golib, the glue every Go
// service on the platform needs. The code is in the sub-packages:
//
//	auth       the service's own bearer, and bearer checks with roles;
//	           the edge's credential checks for a service reached directly
//	tlsserve   HTTPS on 443 with a reloading certificate, plain 8080 beside it
//	publicclaim paths of the public origin, claimed on the public ingress
//	publicgrant what a service may publish at the public ingress
//	tlscert    the public certificate from qits-certificates, in memory
//	cors       the edge's CORS rules
//	httpx      traceparent and the X-Qits-* headers, in and out
//	telemetry  OTLP export to qits-observability
//	trust      the platform CA, and a workload certificate
//	db         patient postgres connections and migrations
//	health     /q/health/live and /q/health/ready
//	ids        UUIDv7 ids
//	live       a service's live event stream: the hub, and the listener
//	contracts  pact provider verification with pact-go, and its report
//	publishes  which events a test published, by name: the bus's observer
//	docker     the docker CLI as the system runner drives it
//
// The module path is qits.<QITS_DOMAIN>/qits-integrations-golib. The go.mod
// module line is the only place the domain is written: no package imports
// another package of this module, and every address is built from
// QITS_DOMAIN at run time. modulepath_test.go keeps it that way.
package golib
