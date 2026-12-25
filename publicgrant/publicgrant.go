// Package publicgrant is the one definition of what a service may publish at
// the public ingress (qits-5263): the paths of its project's public host, who
// may ask under each, the cookies it may set there, and whether it issues
// download keys. The deployer builds a Grant and gives it to the idp, the idp
// stores it and states it in the service's token (Claim), the CA copies it
// into the workload certificate as URI names (Grant.URIs), and the ingress
// reads it from there (FromURIs).
//
// The JSON, of at most MaxBytes:
//
//	{"host":"nodes.public.example.org","issuer":false,"paths":[{"path":"/join","access":"open","cookies":["state"]}]}
//
// The URI names, one for each path and one if the service is an issuer:
//
//	urn:qits:public:nodes.public.example.org/join?access=open&cookie=state
//	urn:qits:public-issuer:nodes.public.example.org
//
// The rules are those that the ingress and the deployer had each for
// themselves; where one was stricter, its rule is the one here. The limit on
// the cookies of all applications together is not among them: one grant does
// not tell what the others have.
package publicgrant

import (
	"bytes"
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// The access of a path: AccessOpen lets anyone ask, AccessKey only a request
// with a valid download key. There is no default.
const (
	AccessOpen = "open"
	AccessKey  = "key"
)

// The limits of one grant, which is one application's.
const (
	// MaxBytes is the size as JSON (Encode): the bearer goes along on every
	// call of the service.
	MaxBytes      = 4096
	MaxPaths      = 32
	MaxPathLength = 200
	// MaxCookies is how many different cookie names all paths have together.
	MaxCookies = 4
)

// Claim is the name of the JWT claim that holds a Grant.
const Claim = "public_endpoints"

const (
	pathURI   = "urn:qits:public:"
	issuerURI = "urn:qits:public-issuer:"
	maxHost   = 253
)

// Grant is what one service may publish. Without paths it grants nothing.
type Grant struct {
	// Host is <project>.public.<domain>.
	Host string `json:"host"`
	// Issuer: the service may send download keys' public keys and ended key
	// ids for Host.
	Issuer bool   `json:"issuer"`
	Paths  []Path `json:"paths"`
}

// Path is one path prefix of the host. Paths of a grant may nest: a request
// belongs to the longest one that covers it.
type Path struct {
	Path string `json:"path"`
	// Access is AccessOpen or AccessKey.
	Access string `json:"access"`
	// Cookies are the names of the cookies that the service may set under
	// Path.
	Cookies []string `json:"cookies"`
}

var (
	pathGrammar = regexp.MustCompile(`^(/[a-z0-9][a-z0-9._-]*)+$`)
	// hostGrammar is <project>.public.<domain>, the project one DNS label.
	hostGrammar = regexp.MustCompile(`^` + label + `\.public\.` + label + `(?:\.` + label + `)*$`)
	// cookieGrammar starts with a letter or digit, so no __Host- or __Secure-
	// name follows it.
	cookieGrammar = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)

	// reserved are the ingress's own prefixes, and those that mean sign-in,
	// so that a redirect target under one of them is never a service's.
	reserved = []string{"/q", "/.well-known", "/auth", "/idp", "/authorize", "/token", "/oauth", "/oauth2", "/oidc"}
	// platformCookies are the login cookies, as normalCookie writes them.
	// cookieGrammar alone refuses the last one.
	platformCookies = []string{"qits-session", "qits-device", "qits-sid", "--host-qits-device"}
)

const label = `[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?`

// normalCookie is name as cookie names are compared with the platform's: in
// lower case, with - for _.
func normalCookie(name string) string { return strings.ReplaceAll(strings.ToLower(name), "_", "-") }

// Host is the public host of a project. It checks neither argument;
// Grant.Validate does.
func Host(project, domain string) string { return project + ".public." + domain }

// IsReserved tells whether path is "/", a reserved prefix, or under one.
func IsReserved(path string) bool {
	return path == "/" || slices.ContainsFunc(reserved, func(r string) bool { return Covers(r, path) })
}

// Overlaps tells whether a and b are equal or one covers the other.
func Overlaps(a, b string) bool { return Covers(a, b) || Covers(b, a) }

// Covers tells whether path is prefix or lies under it, on a segment boundary.
func Covers(prefix, path string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// Parse reads a Grant from JSON and returns it as Normal does. An unknown
// member, one that comes twice, trailing data, more than MaxBytes and a broken
// rule are errors. It does not compare the host's domain: call Validate with
// QITS_DOMAIN for that.
func Parse(raw []byte) (Grant, error) {
	if len(raw) > MaxBytes {
		return Grant{}, fmt.Errorf("publicgrant: %d bytes, at most %d", len(raw), MaxBytes)
	}
	if string(bytes.TrimSpace(raw)) == "null" {
		return Grant{}, errors.New("publicgrant: null is no grant")
	}
	var g Grant
	// This decoder also refuses a member that comes twice or in another case.
	if err := json.Unmarshal(raw, &g, json.RejectUnknownMembers(true)); err != nil {
		return Grant{}, fmt.Errorf("publicgrant: it does not parse: %w", err)
	}
	if err := g.Validate(""); err != nil {
		return Grant{}, err
	}
	return g.Normal(), nil
}

// Validate checks every rule. domain is QITS_DOMAIN, which the host has to be
// below; "" leaves that comparison out. A grant without paths needs no host,
// but one that it has must be valid.
func (g Grant) Validate(domain string) error {
	if g.Empty() && g.Issuer {
		return errors.New("publicgrant: an issuer without paths")
	}
	if g.Host != "" || !g.Empty() {
		if len(g.Host) > maxHost || !hostGrammar.MatchString(g.Host) {
			return fmt.Errorf("publicgrant: %q is no host <project>.public.<domain>, in lower case", g.Host)
		}
		if project, _, _ := strings.Cut(g.Host, "."); domain != "" && g.Host != Host(project, domain) {
			return fmt.Errorf("publicgrant: %s is not below public.%s", g.Host, domain)
		}
	}
	if len(g.Paths) > MaxPaths {
		return fmt.Errorf("publicgrant: %d paths, at most %d", len(g.Paths), MaxPaths)
	}
	paths, cookies := map[string]bool{}, map[string]bool{}
	for _, p := range g.Paths {
		if err := p.validate(); err != nil {
			return err
		}
		if paths[p.Path] {
			return fmt.Errorf("publicgrant: the path %s comes twice", p.Path)
		}
		paths[p.Path] = true
		for _, c := range p.Cookies {
			cookies[c] = true
		}
	}
	if len(cookies) > MaxCookies {
		return fmt.Errorf("publicgrant: %d cookie names over all paths, at most %d", len(cookies), MaxCookies)
	}
	_, err := g.Encode()
	return err
}

func (p Path) validate() error {
	if len(p.Path) > MaxPathLength {
		return fmt.Errorf("publicgrant: a path of %d characters, at most %d", len(p.Path), MaxPathLength)
	}
	if !pathGrammar.MatchString(p.Path) {
		return fmt.Errorf("publicgrant: %q is no path (/segment, each a-z 0-9 . _ - and starting with a letter or digit, no / at the end)", p.Path)
	}
	if IsReserved(p.Path) {
		return fmt.Errorf("publicgrant: %s is reserved (/, %s and anything under them)", p.Path, strings.Join(reserved, ", "))
	}
	if p.Access != AccessOpen && p.Access != AccessKey {
		return fmt.Errorf("publicgrant: the access of %s is open or key, not %q", p.Path, p.Access)
	}
	seen := map[string]bool{}
	for _, c := range p.Cookies {
		if !cookieGrammar.MatchString(c) {
			return fmt.Errorf("publicgrant: %q of %s is no cookie name (A-Z a-z 0-9 _ -, at most 32 bytes, starting with a letter or digit)", c, p.Path)
		}
		if slices.Contains(platformCookies, normalCookie(c)) {
			return fmt.Errorf("publicgrant: %q of %s is a platform login cookie's name", c, p.Path)
		}
		if seen[c] {
			return fmt.Errorf("publicgrant: the cookie %q comes twice on %s", c, p.Path)
		}
		seen[c] = true
	}
	return nil
}

// Empty tells whether g has no paths, so grants nothing.
func (g Grant) Empty() bool { return len(g.Paths) == 0 }

// Normal is a copy with the paths and the cookies sorted and no nil slice. It
// shares no memory with g.
func (g Grant) Normal() Grant {
	paths := make([]Path, len(g.Paths))
	for i, p := range g.Paths {
		p.Cookies = append([]string{}, p.Cookies...)
		slices.Sort(p.Cookies)
		paths[i] = p
	}
	slices.SortFunc(paths, func(a, b Path) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Access, b.Access), slices.Compare(a.Cookies, b.Cookies))
	})
	g.Paths = paths
	return g
}

// Encode is the JSON of Normal: equal grants give equal bytes. More than
// MaxBytes is an error. It checks no other rule.
func (g Grant) Encode() ([]byte, error) {
	raw, err := json.Marshal(g.Normal())
	if err != nil {
		return nil, fmt.Errorf("publicgrant: %w", err)
	}
	if len(raw) > MaxBytes {
		return nil, fmt.Errorf("publicgrant: %d bytes as JSON, at most %d", len(raw), MaxBytes)
	}
	return raw, nil
}

// Equal tells whether g and o state the same, in whatever order.
func (g Grant) Equal(o Grant) bool {
	return g.Host == o.Host && g.Issuer == o.Issuer &&
		slices.EqualFunc(g.Normal().Paths, o.Normal().Paths, func(a, b Path) bool {
			return a.Path == b.Path && a.Access == b.Access && slices.Equal(a.Cookies, b.Cookies)
		})
}

// Merge is what a and b state together, for the time in which two releases of
// a service run: the paths of both, and for a path of both the narrower access
// (key) and the cookies of both. It is an issuer if one of them is. An Empty
// one gives the other; else both need the same host. a, b and the result have
// to be valid, so two valid grants that are over a limit together are an
// error.
func Merge(a, b Grant) (Grant, error) {
	for _, g := range []Grant{a, b} {
		if err := g.Validate(""); err != nil {
			return Grant{}, err
		}
	}
	if b.Empty() {
		return a.Normal(), nil
	}
	if a.Empty() {
		return b.Normal(), nil
	}
	if a.Host != b.Host {
		return Grant{}, fmt.Errorf("publicgrant: the hosts %s and %s do not merge", a.Host, b.Host)
	}
	out := a.Normal()
	out.Issuer = a.Issuer || b.Issuer
	for _, p := range b.Normal().Paths {
		i := slices.IndexFunc(out.Paths, func(o Path) bool { return o.Path == p.Path })
		if i < 0 {
			out.Paths = append(out.Paths, p)
			continue
		}
		at := &out.Paths[i]
		if p.Access == AccessKey {
			at.Access = AccessKey
		}
		for _, c := range p.Cookies {
			if !slices.Contains(at.Cookies, c) {
				at.Cookies = append(at.Cookies, c)
			}
		}
	}
	if err := out.Validate(""); err != nil {
		return Grant{}, fmt.Errorf("the merged grant: %w", err)
	}
	return out.Normal(), nil
}

// URIs are the names that state g in a certificate, sorted by path, the
// issuer's last. A grant without paths has none, whatever its host. A broken
// rule is an error; the domain is not compared.
func (g Grant) URIs() ([]*url.URL, error) {
	if err := g.Validate(""); err != nil {
		return nil, err
	}
	var out []*url.URL
	for _, p := range g.Normal().Paths {
		// Nothing in a valid path or cookie name needs escaping.
		query := "access=" + p.Access
		for _, c := range p.Cookies {
			query += "&cookie=" + c
		}
		out = append(out, &url.URL{Scheme: "urn", Opaque: strings.TrimPrefix(pathURI, "urn:") + g.Host + p.Path, RawQuery: query})
	}
	if g.Issuer {
		out = append(out, &url.URL{Scheme: "urn", Opaque: strings.TrimPrefix(issuerURI, "urn:") + g.Host})
	}
	return out, nil
}

// FromURIs reads a Grant from the URI names of a certificate, in any order.
// It ignores every URI with neither of the two prefixes, such as the
// principal's. stated tells whether one had a prefix.
//
// One with a prefix that is malformed, not written as URIs writes it, there
// twice, of another host than the others, or against a rule is an error, and
// the Grant is then empty. A caller must read an error as "it states
// something, but nothing is granted": stated is true, so it must not fall back
// to another source as for a certificate that states nothing.
//
// It does not compare the host's domain: call Validate with QITS_DOMAIN.
func FromURIs(uris []*url.URL) (g Grant, stated bool, err error) {
	seen := map[string]bool{}
	for _, u := range uris {
		if u == nil {
			continue
		}
		text := u.String()
		rest, isPath := strings.CutPrefix(text, pathURI)
		if !isPath {
			var isIssuer bool
			if rest, isIssuer = strings.CutPrefix(text, issuerURI); !isIssuer {
				continue
			}
		}
		stated = true
		if err != nil {
			continue // the first error stays
		}
		if seen[text] {
			err = fmt.Errorf("publicgrant: %q comes twice", text)
			continue
		}
		seen[text] = true
		host := rest
		if isPath {
			var p Path
			if host, p, err = splitPath(rest); err != nil {
				continue
			}
			g.Paths = append(g.Paths, p)
		} else {
			g.Issuer = true
		}
		if g.Host != "" && host != g.Host {
			err = fmt.Errorf("publicgrant: %q names another host than %s", text, g.Host)
			continue
		}
		g.Host = host
	}
	if err != nil || !stated {
		return Grant{}, stated, err
	}
	// Validate runs first in URIs, so what is compared here is only the
	// writing: the order of the cookies, an escape, a fragment.
	canonical, err := g.URIs()
	if err != nil {
		return Grant{}, true, err
	}
	for _, u := range canonical {
		delete(seen, u.String())
	}
	for text := range seen {
		return Grant{}, true, fmt.Errorf("publicgrant: %q is not in the canonical form", text)
	}
	return g.Normal(), true, nil
}

// splitPath takes <host>/<path>?access=<access>&cookie=<name>... apart. What
// the parts may be is for Validate.
func splitPath(rest string) (host string, p Path, err error) {
	name, query, _ := strings.Cut(rest, "?")
	slash := strings.IndexByte(name, '/')
	if slash < 0 {
		return "", Path{}, fmt.Errorf("publicgrant: %q names no path", pathURI+rest)
	}
	host, p.Path = name[:slash], name[slash:]
	params := strings.Split(query, "&")
	var ok bool
	if p.Access, ok = strings.CutPrefix(params[0], "access="); !ok {
		return "", Path{}, fmt.Errorf("publicgrant: %q does not state its access first", pathURI+rest)
	}
	for _, param := range params[1:] {
		c, ok := strings.CutPrefix(param, "cookie=")
		if !ok {
			return "", Path{}, fmt.Errorf("publicgrant: %q has a parameter that is no cookie", pathURI+rest)
		}
		p.Cookies = append(p.Cookies, c)
	}
	return host, p, nil
}
