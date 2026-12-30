package publicclaim

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// IngressALPN is the registration protocol of the public ingress
// (public-ingress-goservice, qits-5007).
const IngressALPN = "public-ingress/1"

// The deployer hands these to a service whose .config/qits/endpoints.yml
// declares an https endpoint: the public host of its project,
// <project>.public.<domain>, and the port.
const (
	EnvEndpointHost = "QITS_PUBLIC_ENDPOINT_HOST"
	EnvEndpointPort = "QITS_PUBLIC_ENDPOINT_PORT"
)

// ServeIngress registers the paths that endpoints.yml declares on the public
// host of the service's project at the public ingress, and serves the
// requests until ctx ends; then it releases, drains and returns nil. Host
// and port come from QITS_PUBLIC_ENDPOINT_HOST and QITS_PUBLIC_ENDPOINT_PORT;
// without both it does nothing and returns nil at once. It returns an error
// at once when only one is set, or one is not usable.
//
// Handler sees the host and port the client named, in Host and
// X-Forwarded-Host, because installed clients refuse a download whose URL
// names another host than the one they asked. The ingress may be hostile, so
// only a closed list passes: the public host <project>.public.<domain>, in
// lower case, with no port, 443 or 8443 (443 is left out). For any other
// value Handler sees the host and port of the deployer. If Options.PublicHost
// is set, Handler sees that for every request.
//
// With QITS_PUBLIC_SESSION_HOST it keeps one session at each address of that
// name (sessionhost.go). A value that is not a host name is logged as one WARN
// and otherwise ignored. If Options.Address is set, the variable is not read.
func ServeIngress(ctx context.Context, opts Options) error {
	c, err := claimerFromEnv(opts)
	if err != nil || c == nil {
		return err
	}
	c.run(ctx)
	return nil
}

// claimerFromEnv is the claimer for the deployer's variables, or nil when they
// name no public host.
func claimerFromEnv(opts Options) (*claimer, error) {
	host, port, err := endpointFromEnv()
	if err != nil {
		return nil, err
	}
	if host == "" {
		log := opts.Log
		if log == nil {
			log = slog.Default()
		}
		log.Info("no registration at the public ingress: the deployer named no public host", "variable", EnvEndpointHost)
		return nil, nil
	}
	callerFixedHost, callerFixedAddress := opts.PublicHost != "", opts.Address != ""
	c, err := newClaimer(atEndpoint(opts, host, port))
	if err != nil {
		return nil, err
	}
	if !callerFixedHost {
		c.hosts = ingressHosts(host)
	}
	if callerFixedAddress {
		return c, nil
	}
	name, ok := sessionHostFromEnv()
	if !ok {
		c.log.Warn("the variable is not a host name and is ignored; one session is kept, dialled by the public host name", "variable", EnvSessionHost, "value", cut(name))
		return c, nil
	}
	c.sessionHost, c.port = name, port
	return c, nil
}

// atEndpoint fills the defaults of opts for the public host and port.
func atEndpoint(opts Options, host, port string) Options {
	if opts.Address == "" {
		opts.Address = net.JoinHostPort(host, port)
	}
	if opts.ServerName == "" {
		opts.ServerName = host
	}
	if opts.PublicHost == "" {
		opts.PublicHost = host
		if port != DefaultPort { // clients leave out the port of https
			opts.PublicHost = net.JoinHostPort(host, port)
		}
	}
	return opts
}

// ingressPort is the port of the ingress beside DefaultPort. It stays open for
// join lines and agents that name it (qits-5347).
const ingressPort = "8443"

// ingressHosts are the Host values the ingress may pass on for the public host
// host, each with how Handler sees it: without port 443, as clients write it.
func ingressHosts(host string) map[string]string {
	return map[string]string{
		host:                     host,
		host + ":" + DefaultPort: host,
		host + ":" + ingressPort: host + ":" + ingressPort,
	}
}

var endpointHost = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+$`)

// endpointFromEnv is the host and port the deployer named, or "" and "".
func endpointFromEnv() (host, port string, err error) {
	host, port = strings.TrimSpace(os.Getenv(EnvEndpointHost)), strings.TrimSpace(os.Getenv(EnvEndpointPort))
	if host == "" && port == "" {
		return "", "", nil
	}
	if !endpointHost.MatchString(host) {
		return "", "", fmt.Errorf("publicclaim: %s is %q, not a host name", EnvEndpointHost, host)
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return "", "", fmt.Errorf("publicclaim: %s is %q, not a port", EnvEndpointPort, port)
	}
	return host, port, nil
}
