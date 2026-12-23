package contracts

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The state's params need escaping: a slash, a colon and a space, one recorded escaped.
const sentIndex = `{"formatVersion":1,"provider":"qits-demo","states":[{"name":"a package","params":
 {"name":"@scope%2Fa:b","file":"read me.txt","rev":"ticket/a b","tag":"team=a&b","etag":"\"v1\"","id":"id-1"},"operations":[
 {"operationId":"getFile","method":"GET","path":"/demo/api/packages/{name}/files/{file}","query":{"rev":"{rev}","tag":["x","{tag}"]},"status":204},
 {"operationId":"rename","method":"POST","path":"/demo/api/packages/{name}/rename","contentType":"application/json","body":{"refs":[{"id":"{id}"}],"to":"x"},"status":204},
 {"operationId":"grant","method":"POST","path":"/demo/api/grant","contentType":"application/x-www-form-urlencoded","body":"kind=a&subject={rev}","status":204},
 {"operationId":"upload","method":"PUT","path":"/demo/api/packages/{name}/logo","contentType":"image/png","bodyBase64":"iVBORwAKGgo=","status":204}
 ]}]}`

const (
	fileOK   = "/demo/api/packages/@scope%2Fa%3Ab/files/read%20me.txt?rev=ticket%2Fa+b&tag=x&tag=team%3Da%26b"
	renameOK = "/demo/api/packages/@scope%2Fa:b/rename"
)

// sentCase is what a consumer sends for an operation, and what the test says of it ("": it passes).
type sentCase struct {
	operation, target, etag, body string
	want                          []string
}

var sentCases = map[string]sentCase{
	"the recorded request":   {"getFile", fileOK, `"v1"`, "", nil},
	"the path escaped more":  {"getFile", strings.Replace(fileOK, "read%20me", "%72ead%20me", 1), `"v1"`, "", nil},
	"the recorded JSON body": {"rename", renameOK, "", `{"refs":[{"id":"id-1"}],"to":"x"}`, nil},
	"the recorded form":      {"grant", "/demo/api/grant", "", "subject=ticket%2Fa+b&kind=a", nil},
	"the recorded bytes":     {"upload", "/demo/api/packages/@scope%2Fa:b/logo", "", "\x89PNG\x00\n\x1a\n", nil},

	"another path": {"rename", "/demo/api/packages/@scope%2Fa:b/renames", "", `{"refs":[{"id":"id-1"}],"to":"x"}`,
		[]string{"POST /demo/api/packages/@scope%2Fa:b/renames", "POST /demo/api/packages/@scope%2Fa:b/rename"}},
	"another param": {"getFile", strings.Replace(fileOK, "a%3Ab", "c", 1), `"v1"`, "",
		[]string{"GET /demo/api/packages/@scope%2Fc/files/read%20me.txt", "GET /demo/api/packages/@scope%2Fa:b/files/read me.txt"}},
	"a missing segment": {"getFile", strings.Replace(fileOK, "/files/", "/", 1), `"v1"`, "", []string{"the consumer sent GET"}},
	"a trailing slash":  {"rename", renameOK + "/", "", `{"refs":[{"id":"id-1"}],"to":"x"}`, []string{"the consumer sent POST"}},
	"a slash for %2F":   {"rename", strings.Replace(renameOK, "%2F", "/", 1), "", `{"refs":[{"id":"id-1"}],"to":"x"}`, []string{"the consumer sent POST"}},
	"escaped twice":     {"rename", strings.Replace(renameOK, "%2F", "%252F", 1), "", `{"refs":[{"id":"id-1"}],"to":"x"}`, []string{"the consumer sent POST"}},

	"another query value":    {"getFile", strings.Replace(fileOK, "rev=ticket", "rev=other", 1), `"v1"`, "", []string{"the query rev", "other/a b", "ticket/a b"}},
	"another repeated value": {"getFile", strings.Replace(fileOK, "team", "tame", 1), `"v1"`, "", []string{"the query tag", "tame=a&b", "team=a&b"}},
	"another header":         {"getFile", fileOK, `"v2"`, "", []string{"the header If-None-Match", `"v2"`, `"v1"`}},
	"another JSON value":     {"rename", renameOK, "", `{"refs":[{"id":"id-2"}],"to":"x"}`, []string{"the body field $.refs[0].id", "id-2", "id-1"}},
	"another form value":     {"grant", "/demo/api/grant", "", "subject=main&kind=a", []string{"the body field $.subject", "main", "ticket/a b"}},
}

func sentRow(t *testing.T, operation, etag string, call func(ctx context.Context, base string) error) ConsumerPact {
	g := MustReadGoldenMasters(t, masters(sentIndex, nil), "qits-demo-service")
	row := GoldenRow{Trigger: OnOperation("use"), State: "a package", OperationID: operation,
		Call: func(ctx context.Context, base string, _ Operation) error { return call(ctx, base) }}
	if etag != "" {
		row.RequestHeaders = map[string]string{"If-None-Match": "{etag}"}
	}
	return g.Pact(t, "qits-a-service", nil, row)
}

func (c sentCase) send(ctx context.Context, base string) error {
	method, contentType := "POST", "application/json"
	switch c.operation {
	case "getFile":
		method, contentType = "GET", ""
	case "grant":
		contentType = "application/x-www-form-urlencoded"
	case "upload":
		method, contentType = "PUT", "image/png"
	}
	req, err := http.NewRequestWithContext(ctx, method, base+c.target, strings.NewReader(c.body))
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.etag != "" {
		req.Header.Set("If-None-Match", c.etag)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return fmt.Errorf("status %d", res.StatusCode)
	}
	return nil
}

// A row fails when the consumer sends another request than the recorded one
// with its params, although the mock server matches those by type.
func TestARowFailsOnAnotherRequestThanTheRecorded(t *testing.T) {
	if name := os.Getenv("CHILD_CASE"); os.Getenv(childEnv) != "" {
		c := sentCases[name]
		fakeRepo(t, nil)
		sentRow(t, c.operation, c.etag, c.send).Run(t)
		return
	}
	for name, c := range sentCases {
		t.Run(name, func(t *testing.T) {
			out, err := runChild(t, "TestARowFailsOnAnotherRequestThanTheRecorded", "CHILD_CASE="+name, UpdateEnv+"=true")
			if (err != nil) != (len(c.want) > 0) {
				t.Fatalf("failed: %v, want a failure: %v\n%s", err, len(c.want) > 0, out)
			}
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("the failure does not say %q:\n%s", w, out)
				}
			}
		})
	}
}

// The pact keeps the type match and the generator, so no provider sees a change.
// A consumer may send its request twice; a stray one beside it fails the row.
func TestARequestSentTwicePassesAndAStrayOneFails(t *testing.T) {
	ok := sentCases["the recorded JSON body"]
	if os.Getenv(childEnv) != "" {
		fakeRepo(t, nil)
		sentRow(t, "rename", "", func(ctx context.Context, base string) error {
			stray := ok
			stray.target = "/demo/api/stray"
			_ = stray.send(ctx, base)
			return ok.send(ctx, base)
		}).Run(t)
		return
	}
	out, err := runChild(t, "TestARequestSentTwicePassesAndAStrayOneFails", UpdateEnv+"=true")
	if err == nil || !strings.Contains(out, "the consumer sent POST /demo/api/stray") {
		t.Fatalf("a stray request passes: %v\n%s", err, out)
	}
	root := fakeRepo(t, nil)
	t.Setenv(UpdateEnv, "true")
	p := sentRow(t, "rename", "", func(ctx context.Context, base string) error {
		if err := ok.send(ctx, base); err != nil {
			return err
		}
		return ok.send(ctx, base)
	})
	p.Run(t)
	raw, err := os.ReadFile(filepath.Join(root, PactsDir, p.File()))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{`"expression": "/demo/api/packages/${name}/rename"`, `"path": "/demo/api/packages/@scope%2Fa:b/rename"`, `"match": "type"`} {
		if !strings.Contains(string(raw), w) {
			t.Errorf("the pact does not hold %s:\n%s", w, raw)
		}
	}
}

// The recorder changes nothing on the way: escaping, headers, bytes, and an
// answer that streams or switches protocols.
func TestTheRecorderPassesEverythingOn(t *testing.T) {
	const blob = "\x00\x01\xff"
	step := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ws":
			conn, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			_ = rw.Flush()
			line, _ := rw.ReadString('\n')
			_, _ = io.WriteString(conn, "echo "+line)
		case "/stream":
			_, _ = io.WriteString(w, "first\n")
			_ = http.NewResponseController(w).Flush()
			<-step
			_, _ = io.WriteString(w, "second\n")
		default:
			dump, _ := httputil.DumpRequest(r, true)
			w.Header().Set("X-Seen", base64.StdEncoding.EncodeToString(dump))
			_, _ = io.WriteString(w, blob)
		}
	}))
	defer backend.Close()
	var sent sentRequests
	front, err := sent.front(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer front.Close()

	req, _ := http.NewRequest("PUT", front.URL+"/a%2Fb//c%20d/?q=a;b&r=%zz", strings.NewReader(blob))
	req.Header.Set("X-Forwarded-Host", "public.example")
	req.Header.Set("X-Forwarded-For", "192.0.2.1")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	seen, _ := base64.StdEncoding.DecodeString(res.Header.Get("X-Seen"))
	for _, w := range []string{"PUT /a%2Fb//c%20d/?q=a;b&r=%zz ", "X-Forwarded-Host: public.example\r\n", "X-Forwarded-For: 192.0.2.1\r\n", "\r\n\r\n" + blob} {
		if !bytes.Contains(seen, []byte(w)) {
			t.Errorf("the mock server did not see %q:\n%q", w, seen)
		}
	}
	if string(body) != blob {
		t.Errorf("the answer = %q", body)
	}
	if got := sent.requests(); len(got) != 1 || got[0].url.EscapedPath() != "/a%2Fb//c%20d/" || string(got[0].body) != blob {
		t.Errorf("recorded %+v", got)
	}

	res, err = http.Get(front.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	first := make([]byte, len("first\n"))
	if _, err := io.ReadFull(res.Body, first); err != nil || string(first) != "first\n" {
		t.Fatalf("the first line = %q, %v", first, err)
	}
	close(step)
	if rest, _ := io.ReadAll(res.Body); string(rest) != "second\n" {
		t.Errorf("the rest = %q", rest)
	}
	res.Body.Close()

	req, _ = http.NewRequest("GET", front.URL+"/ws", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	conn, ok := res.Body.(io.ReadWriteCloser)
	if res.StatusCode != http.StatusSwitchingProtocols || !ok {
		t.Fatalf("the upgrade answered %d", res.StatusCode)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "hello\n")
	if got, _ := io.ReadAll(conn); string(got) != "echo hello\n" {
		t.Errorf("the websocket said %q", got)
	}
}

func TestSamePath(t *testing.T) {
	for _, c := range []struct {
		recorded, sent string
		want           bool
	}{
		{"/a/b:c", "/a/b%3Ac", true},
		{"/a/b%3ac", "/a/b%3Ac", true},
		{"/a/b c", "/a/b%20c", true},
		{"/a/100%", "/a/100%25", true},
		{"/a/b/c", "/a/b%2Fc", false},
		{"/a/b c", "/a/b+c", false},
		{"/a/b", "/a/b/", false},
		{"/a/b", "/a//b", false},
		{"/a/b", "/a/B", false},
		{"/a/b", "/a/x/../b", false},
	} {
		if got := samePath(c.recorded, c.sent); got != c.want {
			t.Errorf("samePath(%q, %q) = %v", c.recorded, c.sent, got)
		}
	}
}

func TestAtWalksAGeneratorsPath(t *testing.T) {
	v := bodyValue("application/json", `{"a":{"b-c":[["x",{"d":"y"}]]}}`)
	if got, ok := at(v, "$.a['b-c'][0][1].d"); !ok || got != "y" {
		t.Errorf("at = %v, %v", got, ok)
	}
	for _, p := range []string{"$.a[0]", "$.a.x", "$.a['b-c'][1]", "$..a"} {
		if got, ok := at(v, p); ok {
			t.Errorf("at %s = %v", p, got)
		}
	}
	if got := bodyValue("text/plain", "not JSON"); got != "not JSON" {
		t.Errorf("text = %v", got)
	}
	if got, _ := at(bodyValue("application/x-www-form-urlencoded; charset=UTF-8", url.Values{"a": {"b c"}}.Encode()), "$.a"); got != "b c" {
		t.Errorf("form field = %v", got)
	}
}
