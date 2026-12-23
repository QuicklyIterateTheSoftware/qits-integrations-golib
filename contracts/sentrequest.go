package contracts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// The mock server compares a provider-state value (a path, query value, header
// or body field with a {param}) by type, so any path of the right method
// passes (qits-4804). Another matcher would change every published pact.
// Instead a recording proxy stands before the mock server, and the requests it
// saw are compared with the pact just written: wherever the pact has a
// provider-state generator, each request must carry the example.

// sentRequest is one request as the consumer sent it.
type sentRequest struct {
	method string
	url    *url.URL
	header http.Header
	body   []byte
}

// sentRequests keeps the requests that passed its proxy.
type sentRequests struct {
	mu   sync.Mutex
	sent []sentRequest
}

func (r *sentRequests) requests() []sentRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.sent)
}

// front starts a proxy that records each request and hands it to the mock
// server at target unchanged: path escaping, headers and body bytes.
func (r *sentRequests) front(target string) (*httptest.Server, error) {
	to, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(to)
			// ReverseProxy drops the X-Forwarded-*, hop-by-hop and unparsable query parts; a pact may name them.
			p.Out.URL.RawQuery = p.In.URL.RawQuery
			p.Out.Header = p.In.Header.Clone()
		},
		// No compression of its own: the consumer negotiates that. No proxy: the mock server is local.
		Transport:     &http.Transport{DisableCompression: true, DisableKeepAlives: true},
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// The mock server reads the whole body before it answers, so reading it here holds nothing up.
		body, err := io.ReadAll(req.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(body) > 0 {
			req.Body = io.NopCloser(bytes.NewReader(body))
		}
		r.mu.Lock()
		r.sent = append(r.sent, sentRequest{method: req.Method, url: req.URL, header: req.Header.Clone(), body: body})
		r.mu.Unlock()
		proxy.ServeHTTP(w, req)
	})), nil
}

// pactRequest is an interaction's request in the pact file.
type pactRequest struct {
	Method  string              `json:"method"`
	Path    string              `json:"path"`
	Query   map[string][]string `json:"query"`
	Headers map[string][]string `json:"headers"`
	Body    struct {
		Content     any    `json:"content"`
		ContentType string `json:"contentType"`
	} `json:"body"`
	Generators struct {
		Path   *json.RawMessage           `json:"path"`
		Query  map[string]json.RawMessage `json:"query"`
		Header map[string]json.RawMessage `json:"header"`
		Body   map[string]json.RawMessage `json:"body"`
	} `json:"generators"`
}

// checkSent fails t for each request that is not the one the pact at file
// holds for row. Every request counts, as the mock server already fails a
// stray one where the route has no parameter; the same request sent twice (a
// retry, a poll) is fine.
func checkSent(t *testing.T, file string, row Row, sent []sentRequest) {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("contracts: pact-go wrote no pact: %v", err)
	}
	want, err := requestOf(raw, row)
	if err != nil {
		t.Fatal(err)
	}
	said := map[string]bool{}
	for _, s := range sent {
		for _, d := range differences(want, s) {
			if !said[d] {
				said[d] = true
				t.Errorf("contracts: %s [%s]: %s", row.Description(), row.State, d)
			}
		}
	}
}

func requestOf(raw []byte, row Row) (pactRequest, error) {
	var pact struct {
		Interactions []struct {
			Description    string `json:"description"`
			ProviderStates []struct {
				Name string `json:"name"`
			} `json:"providerStates"`
			Request pactRequest `json:"request"`
		} `json:"interactions"`
	}
	if err := json.Unmarshal(raw, &pact); err != nil {
		return pactRequest{}, fmt.Errorf("contracts: the pact is not JSON: %w", err)
	}
	for _, i := range pact.Interactions {
		state := ""
		if len(i.ProviderStates) > 0 {
			state = i.ProviderStates[0].Name
		}
		if i.Description == row.Description() && state == row.State {
			return i.Request, nil
		}
	}
	return pactRequest{}, fmt.Errorf("contracts: the pact holds no interaction %q [%s]", row.Description(), row.State)
}

// differences are the provider-state values of want that s does not carry.
func differences(want pactRequest, s sentRequest) []string {
	if want.Generators.Path != nil && !samePath(want.Path, s.url.EscapedPath()) {
		// Another route: its query and body say nothing more.
		return []string{fmt.Sprintf("the consumer sent %s %s, the provider recorded %s %s",
			s.method, s.url.EscapedPath(), want.Method, want.Path)}
	}
	var out []string
	differs := func(what string, got, recorded any) {
		out = append(out, fmt.Sprintf("%s %s: %s: the consumer sent %v, the provider recorded %v",
			s.method, s.url.EscapedPath(), what, got, recorded))
	}
	query := s.url.Query()
	for _, key := range sortedKeys(want.Generators.Query) {
		name, at := key, -1
		if _, ok := want.Query[key]; !ok {
			name, at = indexed(key) // attr[2]: the third value of attr
		}
		got, recorded := query[name], want.Query[name]
		if at >= 0 && at < len(got) && at < len(recorded) {
			got, recorded = got[at:at+1], recorded[at:at+1]
		}
		if !slices.Equal(got, recorded) {
			differs("the query "+key, got, recorded)
		}
	}
	for _, name := range sortedKeys(want.Generators.Header) {
		got, recorded := headerValues(s.header.Values(name)), []string(nil)
		for k, v := range want.Headers {
			if strings.EqualFold(k, name) {
				recorded = headerValues(v)
			}
		}
		if !slices.Equal(got, recorded) {
			if strings.EqualFold(name, "Authorization") {
				got, recorded = []string{"another credential"}, []string{"{param}"} // no token in a test log
			}
			differs("the header "+name, got, recorded)
		}
	}
	if len(want.Generators.Body) == 0 {
		return out
	}
	recorded, sent := want.Body.Content, bodyValue(want.Body.ContentType, string(s.body))
	if text, ok := recorded.(string); ok {
		recorded = bodyValue(want.Body.ContentType, text)
	}
	for _, p := range sortedKeys(want.Generators.Body) {
		if strings.Contains(p, "[*]") {
			continue // every element of a list matched by type: the row asks for no single value
		}
		w, ok := at(recorded, p)
		if !ok {
			out = append(out, fmt.Sprintf("the pact names the body field %s, which its example does not hold", p))
			continue
		}
		if g, _ := at(sent, p); !reflect.DeepEqual(g, w) {
			differs("the body field "+p, g, w)
		}
	}
	return out
}

// samePath tells whether two escaped paths name the same resource: the same
// segments once each is unescaped. So %3A is ":" and %7e is "~", but an
// escaped slash is no separator, and a trailing slash is one segment more.
func samePath(recorded, sent string) bool {
	a, b := strings.Split(recorded, "/"), strings.Split(sent, "/")
	return slices.EqualFunc(a, b, func(x, y string) bool { return unescapeSegment(x) == unescapeSegment(y) })
}

func unescapeSegment(s string) string {
	if u, err := url.PathUnescape(s); err == nil {
		return u
	}
	return s // an example with a bare %: itself
}

var indexedKey = regexp.MustCompile(`^(.*)\[(\d+)\]$`)

func indexed(key string) (string, int) {
	if m := indexedKey.FindStringSubmatch(key); m != nil {
		at, _ := strconv.Atoi(m[2])
		return m[1], at
	}
	return key, -1
}

// headerValues are a header's values, a comma list the same as repeated lines.
func headerValues(lines []string) []string {
	var out []string
	for v := range strings.SplitSeq(strings.Join(lines, ","), ",") {
		out = append(out, strings.TrimSpace(v))
	}
	return out
}

// bodyValue is a body as the generators' paths see it: a form as an object of its fields.
func bodyValue(contentType, text string) any {
	if media, _, _ := strings.Cut(contentType, ";"); strings.EqualFold(strings.TrimSpace(media), "application/x-www-form-urlencoded") {
		form, _ := url.ParseQuery(text)
		out := map[string]any{}
		for k, vs := range form {
			out[k] = strings.Join(vs, "&") // formBody writes no repeated field as a generator
		}
		return out
	}
	var v any
	if json.Unmarshal([]byte(text), &v) != nil {
		return text
	}
	return v
}

var bodyStep = regexp.MustCompile(`^(?:\.([^.\[]+)|\['([^']*)'\]|\[(\d+)\])`)

// at is the value at a generator's path: $.claims[0].clientId, $['git-ref'].
func at(v any, p string) (any, bool) {
	for rest := strings.TrimPrefix(p, "$"); rest != ""; {
		m := bodyStep.FindStringSubmatch(rest)
		if m == nil {
			return nil, false
		}
		rest = rest[len(m[0]):]
		if m[3] != "" {
			i, _ := strconv.Atoi(m[3])
			list, ok := v.([]any)
			if !ok || i >= len(list) {
				return nil, false
			}
			v = list[i]
			continue
		}
		o, _ := v.(map[string]any)
		child, ok := o[m[1]+m[2]]
		if !ok {
			return nil, false
		}
		v = child
	}
	return v, true
}
