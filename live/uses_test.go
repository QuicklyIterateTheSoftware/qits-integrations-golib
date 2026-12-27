package live

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// The two services the hub is made for (qits-5566), as small as they go: they
// show that the API fits both.

type lease struct {
	ID       string `json:"id"`
	OwnerApp string `json:"ownerApp"`
	State    string `json:"state"`
	MemoryMB int    `json:"memoryMb"`
	version  int64
}

func leaseFrame(l lease) Frame {
	return Frame{Kind: "lease", ID: l.ID, Row: l, Rev: l.version, Scope: l.OwnerApp}
}

// qits-system tells an owner each change of its leases, and qits-release, the
// owner, listens: a memory change wakes the step that waits for it.
func TestUseLeasesOfTheirOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		table := []lease{{"l-1", "qits-release", "RUNNING", 512, 1}, {"l-2", "qits-workspaces", "RUNNING", 512, 1}}
		hub := NewHub(t.Context(), Options{})
		streamLeases := func(w http.ResponseWriter, r *http.Request) { // a raw operation of apigen
			owner := r.Header.Get("Authorization")[len("Bearer "):]
			err := hub.Serve(w, r, Subscription{
				Until: time.Now().Add(time.Hour),
				Sees:  func(f Frame) bool { return f.Scope == owner },
				State: func(context.Context) (out []Frame, _ error) {
					for _, l := range table {
						out = append(out, leaseFrame(l))
					}
					return out, nil
				},
			})
			if err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
			}
		}
		srv := httptest.NewTestServer(t, http.HandlerFunc(streamLeases))

		woken := make(chan lease, 10)
		client := srv.Client()
		client.Transport = bearer{"qits-release", client.Transport}
		stop := listen(t, ListenOptions{URL: "http://system.test/system/api/live", HTTP: client, Frame: func(m Message) {
			var l lease
			if m.Kind != "lease" || json.Unmarshal(m.Row, &l) != nil {
				return
			}
			woken <- l
		}})
		defer stop()
		if l := <-woken; l.ID != "l-1" || l.MemoryMB != 512 {
			t.Fatal(l)
		}
		hub.Publish(leaseFrame(lease{"l-2", "qits-workspaces", "RUNNING", 1024, 2}))
		hub.Publish(leaseFrame(lease{"l-1", "qits-release", "RUNNING", 2048, 2}))
		if l := <-woken; l.ID != "l-1" || l.MemoryMB != 2048 {
			t.Fatal(l)
		}
	})
}

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

type stepScope struct{ request, project string }

// qits-release tells the page of one request every change, and a project's
// list only which requests to read.
func TestUseOneRequestAndTheListOfAProject(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub(t.Context(), Options{})
		stepChanged := func(request, project, id, state string, movedInTheQueue ...string) {
			hub.Publish(Frame{Kind: "step", ID: id, Row: map[string]string{"state": state}, Scope: stepScope{request, project}})
			hub.Touch("requests", stepScope{project: project}, append(movedInTheQueue, request)...)
		}
		srv := httptest.NewTestServer(t, answers(hub, func(r *http.Request) Subscription {
			if request := r.URL.Query().Get("request"); request != "" {
				return Subscription{Sees: func(f Frame) bool { return f.Scope.(stepScope).request == request }}
			}
			project := r.URL.Query().Get("project")
			return Subscription{Sees: func(f Frame) bool {
				return f.Kind == "requests" && f.Scope.(stepScope).project == project
			}}
		}))
		page, list := dial(t, srv, "/?request=rr-1"), dial(t, srv, "/?project=qits")
		page.want(isReady)
		list.want(isReady)
		for _, state := range []string{"QUEUED", "RUNNING", "SUCCEEDED"} {
			stepChanged("rr-1", "qits", "s-1", state, "rr-7")
			stepChanged("rr-2", "qits", "s-2", state)
			stepChanged("rr-9", "other", "s-9", state)
			page.want(fmt.Sprintf(`{"kind":"step","id":"s-1","row":{"state":%q}}`, state))
			synctest.Wait()
		}
		// Two frames for eighteen changes: one at once, one a second later.
		var first, second envelope
		_ = json.Unmarshal([]byte(list.next()), &first)
		_ = json.Unmarshal([]byte(list.next()), &second)
		slices.Sort(second.IDs)
		if first.Kind != "requests" || fmt.Sprint(second.IDs) != "[rr-1 rr-2 rr-7]" {
			t.Fatal(first, second)
		}
		list.want(isPing)
	})
}
