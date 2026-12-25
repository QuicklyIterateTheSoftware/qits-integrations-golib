package publicgrant

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"fmt"
	"math/big"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const testHost = "nodes.public.example.org"

func grant(paths ...Path) Grant { return Grant{Host: testHost, Paths: paths} }

func open(path string, cookies ...string) Path {
	return Path{Path: path, Access: AccessOpen, Cookies: cookies}
}

func key(path string, cookies ...string) Path {
	return Path{Path: path, Access: AccessKey, Cookies: cookies}
}

// wantErr checks that err has want in it, or is nil when want is "".
func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Fatalf("unexpected error: %v", err)
	case want != "" && err == nil:
		t.Fatalf("no error, want one with %q", want)
	case want != "" && !strings.Contains(err.Error(), want):
		t.Fatalf("the error is %q, want one with %q", err, want)
	}
}

func parseURIs(t *testing.T, texts ...string) []*url.URL {
	t.Helper()
	var out []*url.URL
	for _, text := range texts {
		u, err := url.Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, u)
	}
	return out
}

func texts(uris []*url.URL) []string {
	var out []string
	for _, u := range uris {
		out = append(out, u.String())
	}
	return out
}

func manyPaths(n, length int) []Path {
	var out []Path
	for i := range n {
		p := fmt.Sprintf("/p%02d", i)
		out = append(out, open(p+strings.Repeat("x", length-len(p))))
	}
	return out
}

func TestValidate(t *testing.T) {
	label63 := strings.Repeat("a", 63)
	// 63+8 characters and labels of 64 with their dot: 253 in all.
	host253 := label63 + ".public." + strings.Repeat(label63+".", 2) + strings.Repeat("a", 54)
	at := func(host string) Grant { return Grant{Host: host, Paths: []Path{open("/a")}} }
	cases := map[string]struct {
		g      Grant
		domain string
		want   string
	}{
		"empty":                     {Grant{}, "example.org", ""},
		"empty with host":           {Grant{Host: testHost}, "example.org", ""},
		"empty with a broken host":  {Grant{Host: "nodes"}, "", "is no host"},
		"empty with a foreign host": {Grant{Host: testHost}, "example.com", "not below"},
		"issuer without paths":      {Grant{Host: testHost, Issuer: true}, "", "issuer without paths"},
		"issuer":                    {Grant{Host: testHost, Issuer: true, Paths: []Path{open("/a")}}, "example.org", ""},

		"no host":                  {at(""), "", "is no host"},
		"domain not compared":      {at(testHost), "", ""},
		"the domain":               {at(testHost), "example.org", ""},
		"another domain":           {at(testHost), "example.com", "not below"},
		"a parent domain":          {at(testHost), "org", "not below"},
		"a domain below":           {at("nodes.public.a.example.org"), "example.org", "not below"},
		"one label domain":         {at("nodes.public.localhost"), "localhost", ""},
		"public twice":             {at("nodes.public.public.example.org"), "public.example.org", ""},
		"project of two labels":    {at("a.b.public.example.org"), "", "is no host"},
		"no project":               {at("public.example.org"), "", "is no host"},
		"empty project":            {at(".public.example.org"), "", "is no host"},
		"no public":                {at("nodes.private.example.org"), "", "is no host"},
		"no domain":                {at("nodes.public."), "", "is no host"},
		"upper case":               {at("Nodes.public.example.org"), "", "is no host"},
		"trailing dot":             {at(testHost + "."), "", "is no host"},
		"port":                     {at(testHost + ":8443"), "", "is no host"},
		"line end":                 {at(testHost + "\n"), "", "is no host"},
		"project starts with -":    {at("-a.public.example.org"), "", "is no host"},
		"project ends with -":      {at("a-.public.example.org"), "", "is no host"},
		"project of 63":            {at(label63 + ".public.example.org"), "", ""},
		"project of 64":            {at(label63 + "a.public.example.org"), "", "is no host"},
		"domain label ends with -": {at("a.public.example-.org"), "", "is no host"},
		"host of 253":              {at(host253), "", ""},
		"host of 254":              {at(host253 + "a"), "", "is no host"},

		"nested":            {grant(open("/join"), key("/join/sh")), "", ""},
		"all characters":    {grant(open("/0a.b_c-d/e..")), "", ""},
		"path twice":        {grant(open("/a"), key("/a")), "", "comes twice"},
		"no path":           {grant(open("")), "", "is no path"},
		"no leading slash":  {grant(open("a")), "", "is no path"},
		"trailing slash":    {grant(open("/a/")), "", "is no path"},
		"empty segment":     {grant(open("/a//b")), "", "is no path"},
		"upper case path":   {grant(open("/A")), "", "is no path"},
		"dot segment":       {grant(open("/a/..")), "", "is no path"},
		"hidden segment":    {grant(open("/a/.b")), "", "is no path"},
		"escape":            {grant(open("/a%2fb")), "", "is no path"},
		"query":             {grant(open("/a?b")), "", "is no path"},
		"path and line end": {grant(open("/a\n")), "", "is no path"},
		"root":              {grant(open("/")), "", "is no path"},
		"path of 200":       {grant(open("/" + strings.Repeat("a", 199))), "", ""},
		"path of 201":       {grant(open("/" + strings.Repeat("a", 200))), "", "201 characters"},
		"32 paths":          {grant(manyPaths(32, 4)...), "", ""},
		"33 paths":          {grant(manyPaths(33, 4)...), "", "33 paths"},
		"over 4 KiB":        {grant(manyPaths(32, 200)...), "", "bytes as JSON"},

		"no access":      {grant(Path{Path: "/a"}), "", "open or key"},
		"access none":    {grant(Path{Path: "/a", Access: "none"}), "", "open or key"},
		"access in caps": {grant(Path{Path: "/a", Access: "Open"}), "", "open or key"},

		"cookies":                 {grant(open("/a", "state", "State", "a_b-c", "0")), "", ""},
		"cookie of 32":            {grant(open("/a", strings.Repeat("c", 32))), "", ""},
		"cookie of 33":            {grant(open("/a", strings.Repeat("c", 33))), "", "no cookie name"},
		"empty cookie":            {grant(open("/a", "")), "", "no cookie name"},
		"cookie with a dot":       {grant(open("/a", "a.b")), "", "no cookie name"},
		"cookie starts with _":    {grant(open("/a", "_a")), "", "no cookie name"},
		"cookie with a prefix":    {grant(open("/a", "__Host-a")), "", "no cookie name"},
		"the device cookie":       {grant(open("/a", "__Host-qits-device")), "", "no cookie name"},
		"cookie twice":            {grant(open("/a", "x", "x")), "", "comes twice on"},
		"session cookie":          {grant(open("/a", "qits-session")), "", "login cookie"},
		"session cookie, other":   {grant(open("/a", "QITS_Session")), "", "login cookie"},
		"old device cookie":       {grant(open("/a", "qits_device")), "", "login cookie"},
		"sid cookie":              {grant(open("/a", "qits-sid")), "", "login cookie"},
		"4 names on many paths":   {grant(open("/a", "a", "b", "c", "d"), open("/b", "a", "b", "c", "d")), "", ""},
		"5 names over both paths": {grant(open("/a", "a", "b", "c"), open("/b", "d", "e")), "", "5 cookie names"},
	}
	if len(host253) != 253 {
		t.Fatalf("host253 has %d characters", len(host253))
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) { wantErr(t, c.g.Validate(c.domain), c.want) })
	}
}

func TestThePathFunctions(t *testing.T) {
	for _, p := range []string{"/", "/q", "/q/x", "/.well-known", "/.well-known/acme", "/auth", "/auth/a/b", "/idp", "/authorize", "/token", "/oauth", "/oauth2", "/oidc", "/oidc/x"} {
		if !IsReserved(p) {
			t.Errorf("%s is not reserved", p)
		}
		if grant(open(p)).Validate("") == nil {
			t.Errorf("a grant may have %s", p)
		}
	}
	for _, p := range []string{"/qx", "/quiet", "/authors", "/tokens", "/oauth3", "/a/q", "/a/auth"} {
		if IsReserved(p) {
			t.Errorf("%s is reserved", p)
		}
		wantErr(t, grant(open(p)).Validate(""), "")
	}
	for _, c := range []struct {
		a, b               string
		aCovers, bCoversIt bool
	}{
		{"/a", "/a", true, true},
		{"/a", "/a/b", true, false},
		{"/a/b", "/a", false, true},
		{"/a", "/ab", false, false},
		{"/a/b", "/a/c", false, false},
		{"/a", "/a/", true, false},
	} {
		if Covers(c.a, c.b) != c.aCovers || Covers(c.b, c.a) != c.bCoversIt {
			t.Errorf("Covers is wrong for %s and %s", c.a, c.b)
		}
		if want := c.aCovers || c.bCoversIt; Overlaps(c.a, c.b) != want || Overlaps(c.b, c.a) != want {
			t.Errorf("Overlaps(%s, %s) is not %v", c.a, c.b, want)
		}
	}
	if got := Host("nodes", "example.org"); got != testHost {
		t.Errorf("Host gives %s", got)
	}
}

func TestParse(t *testing.T) {
	const good = `{"host":"nodes.public.example.org","issuer":true,"paths":[{"path":"/join","access":"open","cookies":["b","a"]}]}`
	one := func(path string) string {
		return `{"host":"nodes.public.example.org","issuer":false,"paths":[` + path + `]}`
	}
	cases := map[string]struct{ raw, want string }{
		"good":                  {good, ""},
		"spaces around":         {" " + good + "\n", ""},
		"empty object":          {`{}`, ""},
		"no paths":              {`{"host":"","issuer":false,"paths":[]}`, ""},
		"no cookies member":     {one(`{"path":"/a","access":"key"}`), ""},
		"4096 bytes":            {good + strings.Repeat(" ", MaxBytes-len(good)), ""},
		"4097 bytes":            {good + strings.Repeat(" ", MaxBytes-len(good)+1), "4097 bytes"},
		"nothing":               {``, "does not parse"},
		"null":                  {` null `, "null is no grant"},
		"a list":                {`[]`, "does not parse"},
		"trailing data":         {good + `{}`, "does not parse"},
		"unknown member":        {`{"hosts":"x"}`, "does not parse"},
		"another case":          {`{"Host":""}`, "does not parse"},
		"duplicate member":      {`{"host":"","host":""}`, "does not parse"},
		"unknown path member":   {one(`{"path":"/a","access":"open","cookies":[],"principal":"x"}`), "does not parse"},
		"duplicate path member": {one(`{"path":"/a","access":"key","access":"open","cookies":[]}`), "does not parse"},
		"wrong type":            {`{"issuer":"true"}`, "does not parse"},
		"broken UTF-8":          {"{\"host\":\"\xff\"}", "does not parse"},
		"no access":             {one(`{"path":"/a","cookies":[]}`), "open or key"},
		"access null":           {one(`{"path":"/a","access":null,"cookies":[]}`), "open or key"},
		"a path of null":        {one(`null`), "is no path"},
		"a broken rule":         {one(`{"path":"/q","access":"open","cookies":[]}`), "reserved"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			g, err := Parse([]byte(c.raw))
			wantErr(t, err, c.want)
			if err != nil && !reflect.DeepEqual(g, Grant{}) {
				t.Errorf("an error comes with %+v", g)
			}
		})
	}
	g, err := Parse([]byte(good))
	wantErr(t, err, "")
	if want := (Grant{Host: testHost, Issuer: true, Paths: []Path{open("/join", "a", "b")}}); !reflect.DeepEqual(g, want) {
		t.Errorf("Parse gives %+v, want %+v", g, want)
	}
}

func TestEncode(t *testing.T) {
	g := grant(key("/join/sh"), open("/join", "state", "other"))
	raw, err := g.Encode()
	wantErr(t, err, "")
	const want = `{"host":"nodes.public.example.org","issuer":false,"paths":[{"path":"/join","access":"open","cookies":["other","state"]},{"path":"/join/sh","access":"key","cookies":[]}]}`
	if string(raw) != want {
		t.Errorf("Encode gives\n%s\nwant\n%s", raw, want)
	}
	if g.Paths[0].Path != "/join/sh" || g.Paths[1].Cookies[0] != "state" {
		t.Error("Encode changed the grant")
	}
	back, err := Parse(raw)
	wantErr(t, err, "")
	if !back.Equal(g) {
		t.Errorf("Parse gives back %+v", back)
	}
	raw, err = Grant{}.Encode()
	wantErr(t, err, "")
	if string(raw) != `{"host":"","issuer":false,"paths":[]}` {
		t.Errorf("the empty grant is %s", raw)
	}
	_, err = grant(manyPaths(32, 200)...).Encode()
	wantErr(t, err, "bytes as JSON, at most 4096")
}

func TestEncodeAtTheLimit(t *testing.T) {
	g := grant(manyPaths(20, 100)...)
	for i := 0; ; i++ {
		raw, err := g.Encode()
		wantErr(t, err, "")
		if len(raw) == MaxBytes {
			break
		}
		p := &g.Paths[i%len(g.Paths)]
		p.Path += "x"
	}
	wantErr(t, g.Validate(""), "")
	g.Paths[0].Path += "x"
	_, err := g.Encode()
	wantErr(t, err, "4097 bytes")
}

func TestNormalAndEqual(t *testing.T) {
	g := grant(open("/b", "y", "x"), Path{Path: "/a", Access: AccessKey})
	n := g.Normal()
	if want := (Grant{Host: testHost, Paths: []Path{{"/a", AccessKey, []string{}}, open("/b", "x", "y")}}); !reflect.DeepEqual(n, want) {
		t.Errorf("Normal gives %+v", n)
	}
	n.Paths[1].Cookies[0] = "changed"
	if !slices.Equal(g.Paths[0].Cookies, []string{"y", "x"}) {
		t.Error("Normal shares memory with the grant")
	}
	if (Grant{}).Normal().Paths == nil {
		t.Error("Normal gives nil paths")
	}
	if !g.Equal(g.Normal()) || !(Grant{}).Equal(Grant{Paths: []Path{}}) {
		t.Error("the order or a nil slice makes a difference")
	}
	for name, o := range map[string]Grant{
		"host":    {Host: "other.public.example.org", Paths: g.Paths},
		"issuer":  {Host: testHost, Issuer: true, Paths: g.Paths},
		"a path":  grant(g.Paths[0]),
		"access":  grant(g.Paths[0], open("/a")),
		"cookies": grant(open("/b", "x"), g.Paths[1]),
	} {
		if g.Equal(o) || o.Equal(g) {
			t.Errorf("%s makes no difference", name)
		}
	}
	if !(Grant{Host: testHost}).Empty() || g.Empty() {
		t.Error("Empty is wrong")
	}
}

func TestMerge(t *testing.T) {
	issuer := func(g Grant) Grant { g.Issuer = true; return g }
	other := Grant{Host: "other.public.example.org", Paths: []Path{open("/a")}}
	cases := map[string]struct {
		a, b, want Grant
		err        string
	}{
		"both empty":        {Grant{}, Grant{}, Grant{}, ""},
		"one empty":         {grant(open("/a")), Grant{}, grant(open("/a")), ""},
		"empty, other host": {Grant{Host: other.Host}, issuer(grant(open("/a"))), issuer(grant(open("/a"))), ""},
		"union":             {grant(open("/b")), grant(open("/a"), key("/b/c")), grant(open("/a"), open("/b"), key("/b/c")), ""},
		"key wins":          {grant(open("/a", "x", "y")), grant(key("/a", "z", "y")), grant(key("/a", "x", "y", "z")), ""},
		"both open":         {grant(open("/a")), grant(open("/a")), grant(open("/a")), ""},
		"issuer":            {issuer(grant(open("/a"))), grant(open("/a")), issuer(grant(open("/a"))), ""},
		"two hosts":         {grant(open("/a")), other, Grant{}, "do not merge"},
		"a broken one":      {grant(open("/a")), grant(Path{Path: "/a"}), Grant{}, "open or key"},
		"a broken empty":    {grant(open("/a")), Grant{Issuer: true}, Grant{}, "issuer without paths"},
		"too many cookies":  {grant(open("/a", "a", "b", "c")), grant(open("/a", "d", "e")), Grant{}, "5 cookie names"},
		"too many paths":    {grant(manyPaths(32, 4)...), grant(open("/other")), Grant{}, "33 paths"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			// Which one is first makes no difference.
			for _, in := range [][2]Grant{{c.a, c.b}, {c.b, c.a}} {
				before := [2]Grant{in[0].Normal(), in[1].Normal()}
				got, err := Merge(in[0], in[1])
				wantErr(t, err, c.err)
				if !got.Equal(c.want) {
					t.Errorf("Merge gives %+v, want %+v", got, c.want)
				}
				if !in[0].Equal(before[0]) || !in[1].Equal(before[1]) {
					t.Error("Merge changed what it was given")
				}
			}
		})
	}
}

func TestURIs(t *testing.T) {
	g := Grant{Host: testHost, Issuer: true, Paths: []Path{key("/join/sh"), open("/join", "state", "other")}}
	uris, err := g.URIs()
	wantErr(t, err, "")
	want := []string{
		"urn:qits:public:nodes.public.example.org/join?access=open&cookie=other&cookie=state",
		"urn:qits:public:nodes.public.example.org/join/sh?access=key",
		"urn:qits:public-issuer:nodes.public.example.org",
	}
	if got := texts(uris); !slices.Equal(got, want) {
		t.Errorf("URIs gives\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	back, stated, err := FromURIs(uris)
	wantErr(t, err, "")
	if !stated || !back.Equal(g) {
		t.Errorf("FromURIs gives %+v, %v", back, stated)
	}
	uris, err = Grant{Host: testHost}.URIs()
	wantErr(t, err, "")
	if len(uris) != 0 {
		t.Errorf("a grant without paths has %v", texts(uris))
	}
	_, err = grant(Path{Path: "/a"}).URIs()
	wantErr(t, err, "open or key")
}

func TestFromURIs(t *testing.T) {
	const (
		a         = "urn:qits:public:nodes.public.example.org/a?access=open"
		principal = "urn:qits:principal:application:nodes"
	)
	many := func(n, length int) []string {
		var out []string
		for _, p := range manyPaths(n, length) {
			out = append(out, pathURI+testHost+p.Path+"?access=open")
		}
		return out
	}
	cases := map[string]struct {
		uris   []string
		stated bool
		want   string
	}{
		"none":                  {nil, false, ""},
		"others only":           {[]string{principal, "https://example.org/a", "urn:qits:publicity:x", "urn:qits:public"}, false, ""},
		"one path":              {[]string{principal, a}, true, ""},
		"issuer first":          {[]string{"urn:qits:public-issuer:" + testHost, a}, true, ""},
		"nested, unsorted":      {[]string{"urn:qits:public:" + testHost + "/a/b?access=key", a}, true, ""},
		"twice":                 {[]string{a, a}, true, "comes twice"},
		"issuer twice":          {[]string{a, "urn:qits:public-issuer:" + testHost, "urn:qits:public-issuer:" + testHost}, true, "comes twice"},
		"one path, two access":  {[]string{a, "urn:qits:public:" + testHost + "/a?access=key"}, true, "comes twice"},
		"two hosts":             {[]string{a, "urn:qits:public:other.public.example.org/b?access=open"}, true, "another host"},
		"issuer of another":     {[]string{a, "urn:qits:public-issuer:other.public.example.org"}, true, "another host"},
		"issuer without paths":  {[]string{"urn:qits:public-issuer:" + testHost}, true, "issuer without paths"},
		"issuer with a path":    {[]string{a, "urn:qits:public-issuer:" + testHost + "/a"}, true, "another host"},
		"nothing but a prefix":  {[]string{"urn:qits:public:"}, true, "names no path"},
		"nothing but issuer":    {[]string{"urn:qits:public-issuer:"}, true, "issuer without paths"},
		"empty host":            {[]string{"urn:qits:public:/a?access=open"}, true, "is no host"},
		"empty host, then one":  {[]string{"urn:qits:public:/b?access=open", a}, true, "is not in the canonical form"},
		"no path":               {[]string{"urn:qits:public:" + testHost + "?access=open"}, true, "names no path"},
		"no access":             {[]string{"urn:qits:public:" + testHost + "/a"}, true, "access first"},
		"empty access":          {[]string{"urn:qits:public:" + testHost + "/a?access="}, true, "open or key"},
		"unknown access":        {[]string{"urn:qits:public:" + testHost + "/a?access=none"}, true, "open or key"},
		"access second":         {[]string{"urn:qits:public:" + testHost + "/a?cookie=b&access=open"}, true, "access first"},
		"access twice":          {[]string{a + "&access=key"}, true, "no cookie"},
		"unknown parameter":     {[]string{a + "&x=y"}, true, "no cookie"},
		"empty parameter":       {[]string{a + "&"}, true, "no cookie"},
		"empty cookie":          {[]string{a + "&cookie="}, true, "no cookie name"},
		"cookies not sorted":    {[]string{a + "&cookie=b&cookie=a"}, true, "canonical"},
		"cookie twice":          {[]string{a + "&cookie=b&cookie=b"}, true, "comes twice"},
		"escaped cookie":        {[]string{a + "&cookie=%62"}, true, "no cookie name"},
		"escaped path":          {[]string{"urn:qits:public:" + testHost + "/%61?access=open"}, true, "is no path"},
		"fragment":              {[]string{a + "#x"}, true, "open or key"},
		"fragment after issuer": {[]string{"urn:qits:public-issuer:" + testHost + "#x"}, true, "issuer without paths"},
		"query after issuer":    {[]string{a, "urn:qits:public-issuer:" + testHost + "?"}, true, "another host"},
		"reserved":              {[]string{"urn:qits:public:" + testHost + "/q?access=open"}, true, "reserved"},
		"upper case host":       {[]string{"urn:qits:public:Nodes.public.example.org/a?access=open"}, true, "is no host"},
		"broken, then good":     {[]string{"urn:qits:public:x", a}, true, "names no path"},
		"good, then broken":     {[]string{a, "urn:qits:public:x"}, true, "names no path"},
		"32 paths":              {many(32, 4), true, ""},
		"33 paths":              {many(33, 4), true, "33 paths"},
		"over 4 KiB":            {many(32, 200), true, "bytes as JSON"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			g, stated, err := FromURIs(parseURIs(t, c.uris...))
			wantErr(t, err, c.want)
			if stated != c.stated {
				t.Errorf("stated is %v", stated)
			}
			if (err != nil || !stated) && !reflect.DeepEqual(g, Grant{}) {
				t.Errorf("nothing is granted, but the grant is %+v", g)
			}
			if err == nil && stated && g.Empty() {
				t.Error("a statement without an error grants nothing")
			}
		})
	}
	if _, stated, err := FromURIs([]*url.URL{nil}); stated || err != nil {
		t.Errorf("a nil URI gives %v, %v", stated, err)
	}
}

// The names have to survive a certificate as the CA makes one.
func TestURIsSurviveACertificate(t *testing.T) {
	principal := parseURIs(t, "urn:qits:principal:application:nodes")
	for name, g := range map[string]Grant{
		"paths and issuer": {Host: testHost, Issuer: true, Paths: []Path{open("/join", "state", "other"), key("/join/sh"), open("/0a.b_c-d")}},
		"32 paths":         grant(manyPaths(32, 60)...),
	} {
		t.Run(name, func(t *testing.T) {
			uris, err := g.URIs()
			wantErr(t, err, "")
			pub, priv, err := ed25519.GenerateKey(rand.Reader)
			wantErr(t, err, "")
			template := &x509.Certificate{
				SerialNumber: big.NewInt(1),
				NotBefore:    time.Now().Add(-time.Minute),
				NotAfter:     time.Now().Add(time.Hour),
				URIs:         append(principal, uris...),
			}
			der, err := x509.CreateCertificate(rand.Reader, template, template, pub, priv)
			wantErr(t, err, "")
			cert, err := x509.ParseCertificate(der)
			wantErr(t, err, "")
			if len(cert.URIs) != len(uris)+1 {
				t.Fatalf("the certificate has %d URIs", len(cert.URIs))
			}
			got, stated, err := FromURIs(cert.URIs)
			wantErr(t, err, "")
			if !stated || !reflect.DeepEqual(got, g.Normal()) {
				t.Errorf("the certificate gives %+v, want %+v", got, g.Normal())
			}
		})
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(`{"host":"nodes.public.example.org","issuer":true,"paths":[{"path":"/join","access":"open","cookies":["b","a"]},{"path":"/a","access":"key"}]}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"host":"nodes.public.example.org","paths":null}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		g, err := Parse(raw)
		if err != nil {
			return
		}
		first, err := g.Encode()
		if err != nil {
			t.Fatalf("Parse takes %q, Encode does not: %v", raw, err)
		}
		again, err := Parse(first)
		if err != nil {
			t.Fatalf("Parse does not take what Encode wrote, %s: %v", first, err)
		}
		if second, err := again.Encode(); err != nil || string(first) != string(second) {
			t.Fatalf("it encodes as %s, then as %s (%v)", first, second, err)
		}
		uris, err := g.URIs()
		if err != nil {
			t.Fatal(err)
		}
		back, stated, err := FromURIs(uris)
		if err != nil || stated == g.Empty() || (stated && !back.Equal(g)) {
			t.Fatalf("the URIs of %s give %+v, %v, %v", first, back, stated, err)
		}
	})
}

// The URIs are the lines of the input.
func FuzzFromURIs(f *testing.F) {
	f.Add("urn:qits:public:nodes.public.example.org/join?access=open&cookie=other&cookie=state\nurn:qits:public-issuer:nodes.public.example.org")
	f.Add("urn:qits:principal:application:nodes\nurn:qits:public:nodes.public.example.org/a?access=key")
	f.Add("urn:qits:public:nodes.public.example.org/%61?access=open#x")
	f.Fuzz(func(t *testing.T, lines string) {
		var uris []*url.URL
		var stating []string
		for line := range strings.SplitSeq(lines, "\n") {
			u, err := url.Parse(line)
			if err != nil {
				continue
			}
			uris = append(uris, u)
			if s := u.String(); strings.HasPrefix(s, pathURI) || strings.HasPrefix(s, issuerURI) {
				stating = append(stating, s)
			}
		}
		g, stated, err := FromURIs(uris)
		if stated != (len(stating) > 0) {
			t.Fatalf("stated is %v for %q", stated, stating)
		}
		if err != nil || !stated {
			if !reflect.DeepEqual(g, Grant{}) || (err != nil && !stated) {
				t.Fatalf("it gives %+v, %v, %v", g, stated, err)
			}
			return
		}
		again, err := g.URIs()
		if err != nil {
			t.Fatal(err)
		}
		got := texts(again)
		slices.Sort(got)
		slices.Sort(stating)
		if !slices.Equal(got, stating) {
			t.Fatalf("%q is taken, but written as %q", stating, got)
		}
	})
}
