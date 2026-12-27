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
// (public-ingress-goservice, qits-5007). The session protocol is that of
// qits-public; the name differs so that no client registers at the wrong one.
const IngressALPN = "public-ingress/1"

// The deployer hands these to a service whose .config/qits/endpoints.yml
// declares an https endpoint: the public host of its project,
// <project>.public.<domain>, and the port.
const (
	EnvEndpointHost = "QITS_PUBLIC_ENDPOINT_HOST"
	EnvEndpointPort = "QITS_PUBLIC_ENDPOINT_PORT"
)

// target is what differs between the two ingresses a client can register at.
type target struct {
	alpn string
	// name is how logs and errors call it; key names its address in the log.
	name, key string
}

var (
	qitsPublic    = target{alpn: ALPN, name: "qits-public", key: "qitsPublic"}
	publicIngress = target{alpn: IngressALPN, name: "public-ingress", key: "publicIngress"}
)

// ServeIngress is Serve for the public ingress. It registers the paths that
// endpoints.yml declares on the public host of the service's project. Host
// and port come from QITS_PUBLIC_ENDPOINT_HOST and QITS_PUBLIC_ENDPOINT_PORT;
// without both it does nothing and returns nil at once. It returns an error
// at once when only one is set, or one is not usable.
//
// Handler sees the host and port the client named, in Host and
// X-Forwarded-Host, because installed clients refuse a download whose URL
// names another host than the one they asked. The ingress may be hostile, so
// only a closed list passes: the public host <project>.public.<domain> and its
// alias, public.qits.<domain> for the project qits, in lower case, with no port, 443 or 8443
// (443 is left out). For any other value Handler sees the host and port of the
// deployer. If Options.PublicHost is set, Handler sees that for every request.
//
// It shares nothing with a Serve in the same process: each has its own
// sessions, backoff, stream cap and drain.
func ServeIngress(ctx context.Context, opts Options) error {
	host, port, err := endpointFromEnv()
	if err != nil {
		return err
	}
	if host == "" {
		log := opts.Log
		if log == nil {
			log = slog.Default()
		}
		log.Info("no registration at the public ingress: the deployer named no public host", "variable", EnvEndpointHost)
		return nil
	}
	c, err := newClaimerAt(publicIngress, atEndpoint(opts, host, port))
	if err != nil {
		return err
	}
	if opts.PublicHost == "" { // the caller's own, not the default of atEndpoint
		c.hosts = ingressHosts(host)
	}
	c.run(ctx)
	return nil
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
	hosts := map[string]string{}
	for _, name := range []string{host, aliasOf(host)} {
		if name == "" {
			continue
		}
		hosts[name] = name
		hosts[name+":"+DefaultPort] = name
		hosts[name+":"+ingressPort] = name + ":" + ingressPort
	}
	return hosts
}

// aliasOf is the old name public.qits.<domain> of the public host
// qits.public.<domain>, or "" for any other host. Only qits ever had one, and
// isPublicHost of package auth knows no other. qits-4989 removes it.
func aliasOf(host string) string {
	domain, ok := strings.CutPrefix(host, "qits."+publicHostLabel+".")
	if !ok || domain == "" {
		return ""
	}
	return publicHostLabel + ".qits." + domain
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
