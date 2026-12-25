package contracts

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// A Java recorder's index (qits-projects-service's, cut to one operation that
// publishes and one that does not), byte for byte.
const javaIndexWithPublishes = `{
  "formatVersion": 1,
  "provider": "qits-projects",
  "publishesRecorded": true,
  "states": [
    {
      "name": "a bug ticket in detail",
      "slug": "a-bug-ticket-in-detail",
      "params": {
        "qualifiedId": "contract-00000001-1"
      },
      "operations": [
        {
          "operationId": "getWork",
          "method": "GET",
          "path": "/projects/api/work/{qualifiedId}",
          "status": 200,
          "file": "a-bug-ticket-in-detail/getWork.json",
          "frozen": {
            "ids": [],
            "instants": [],
            "strings": [],
            "listFilteredTo": null
          }
        },
        {
          "operationId": "setWorkBlocked",
          "method": "POST",
          "path": "/projects/api/work/{qualifiedId}/blocked",
          "body": {
            "blocked": false,
            "reason": "The database team confirmed the new limit."
          },
          "status": 200,
          "file": "a-bug-ticket-in-detail/setWorkBlocked.json",
          "frozen": {
            "ids": [
              "$.block.entityId"
            ],
            "instants": [],
            "strings": [],
            "listFilteredTo": null
          },
          "publishes": [
            "EntityBlockChanged",
            "WorkChanged"
          ]
        }
      ]
    }
  ]
}
`

func TestTheIndexRecordsPublishesAsTheJavaRecordersWriteThem(t *testing.T) {
	without := strings.Replace(javaIndexWithPublishes, "  \"publishesRecorded\": true,\n", "", 1)
	without = strings.Replace(without, `,
          "publishes": [
            "EntityBlockChanged",
            "WorkChanged"
          ]`, "", 1)
	published := map[string][]string{
		"a-bug-ticket-in-detail/getWork":        {},
		"a-bug-ticket-in-detail/setWorkBlocked": {"WorkChanged", "EntityBlockChanged", "WorkChanged"},
	}
	for name, raw := range map[string]string{"without the keys": without, "with them": javaIndexWithPublishes} {
		got, err := indexWithPublishes([]byte(raw), published, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got != javaIndexWithPublishes {
			t.Errorf("%s:\n%s", name, diffLines(javaIndexWithPublishes, got))
		}
	}
}

func TestAnOperationThatWasNotReplayedKeepsItsPublishes(t *testing.T) {
	got, err := indexWithPublishes([]byte(javaIndexWithPublishes), map[string][]string{"a-bug-ticket-in-detail/getWork": nil}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != javaIndexWithPublishes {
		t.Errorf("changed:\n%s", diffLines(javaIndexWithPublishes, got))
	}
}

func TestAnOperationThatNoLongerPublishesLosesTheKey(t *testing.T) {
	got, err := indexWithPublishes([]byte(javaIndexWithPublishes), map[string][]string{"a-bug-ticket-in-detail/setWorkBlocked": {}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, `"publishes"`) || !strings.Contains(got, `"publishesRecorded": true`) {
		t.Errorf("got:\n%s", got)
	}
}

func TestPublishesRecordedGoesAfterTheProvider(t *testing.T) {
	for raw, want := range map[string]string{
		`{"formatVersion":1,"provider":"p","states":[]}`: "{\n  \"formatVersion\": 1,\n  \"provider\": \"p\",\n  \"publishesRecorded\": true,\n  \"states\": []\n}\n",
		`{"formatVersion":1,"states":[]}`:                "{\n  \"formatVersion\": 1,\n  \"publishesRecorded\": true,\n  \"states\": []\n}\n",
		`{"states":[]}`:                                  "{\n  \"publishesRecorded\": true,\n  \"states\": []\n}\n",
	} {
		if got, err := indexWithPublishes([]byte(raw), nil, nil, nil); err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", raw, got, err, want)
		}
	}
}

// testWindow is a recorder as the publishes package's Recorder is one, and
// the bus that reports to it.
type testWindow struct {
	mu    sync.Mutex
	open  bool
	names []string
}

func (w *testWindow) Start() { w.mu.Lock(); w.open, w.names = true, nil; w.mu.Unlock() }
func (w *testWindow) Stop() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	names := w.names
	w.open, w.names = false, nil
	return names
}
func (w *testWindow) publish(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.open {
		w.names = append(w.names, name)
	}
}

const publishingIndex = `{"formatVersion":1,"provider":"qits-demo","states":[{"name":"s","slug":"s","params":{},"operations":[` +
	`{"operationId":"a","method":"POST","path":"/a","status":204},` +
	`{"operationId":"b","method":"GET","path":"/b","status":204,"publishes":["Stale"]}]}]}`

const publishingIndexRecorded = `{
  "formatVersion": 1,
  "provider": "qits-demo",
  "publishesRecorded": true,
  "states": [
    {
      "name": "s",
      "slug": "s",
      "params": {},
      "operations": [
        {
          "operationId": "a",
          "method": "POST",
          "path": "/a",
          "status": 204,
          "publishes": [
            "A",
            "B",
            "Spawned"
          ]
        },
        {
          "operationId": "b",
          "method": "GET",
          "path": "/b",
          "status": 204
        }
      ]
    }
  ]
}
`

// publishingProvider answers /a after publishing B, A and B, and Spawned from
// a goroutine of its own, and /b without publishing; every state it sets up
// publishes SetUp, which no window holds.
func publishingProvider(t *testing.T, w *testWindow) GoldenOptions {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a" {
			w.publish("B")
			w.publish("A")
			w.publish("B")
			done := make(chan struct{})
			go func() { w.publish("Spawned"); close(done) }()
			<-done
		}
		rw.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return GoldenOptions{BaseURL: srv.URL, Dir: "golden-masters", Publishes: w,
		Setup: func(*testing.T, string) map[string]any {
			w.publish("SetUp")
			return nil
		}}
}

// publishingRepo is a repository holding index, the test moved into it.
func publishingRepo(t *testing.T, index string) string {
	root := t.TempDir()
	for name, content := range map[string]string{".git/HEAD": "ref: refs/heads/main\n", "golden-masters/index.json": index} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(root)
	return filepath.Join(root, "golden-masters", "index.json")
}

func TestTheUpdateWritesWhatEachRequestPublished(t *testing.T) {
	index := publishingRepo(t, publishingIndex)
	w := &testWindow{}
	t.Setenv(UpdateEnv, "true")
	CheckGoldenMasters(t, publishingProvider(t, w))
	got, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != publishingIndexRecorded {
		t.Fatalf("the index:\n%s", diffLines(publishingIndexRecorded, string(got)))
	}
	t.Setenv(UpdateEnv, "false")
	CheckGoldenMasters(t, publishingProvider(t, w)) // and holds to it
}

func TestTheWindowIsOneRequest(t *testing.T) {
	publishingRepo(t, publishingIndexRecorded)
	w := &testWindow{}
	var windows [][]string
	opts := publishingProvider(t, w)
	opts.Publishes = windowFunc{start: w.Start, stop: func() []string {
		names := w.Stop()
		windows = append(windows, slices.Clone(names))
		return names
	}}
	CheckGoldenMasters(t, opts)
	want := [][]string{{"B", "A", "B", "Spawned"}, nil}
	if len(windows) != 2 || !slices.Equal(windows[0], want[0]) || len(windows[1]) != 0 {
		t.Fatalf("windows %q, want %q", windows, want)
	}
}

type windowFunc struct {
	start func()
	stop  func() []string
}

func (f windowFunc) Start()         { f.start() }
func (f windowFunc) Stop() []string { return f.stop() }

func TestWithoutARecorderTheIndexIsNotTouched(t *testing.T) {
	index := publishingRepo(t, publishingIndex)
	opts := publishingProvider(t, &testWindow{})
	opts.Publishes = nil
	t.Setenv(UpdateEnv, "true")
	CheckGoldenMasters(t, opts)
	if got, _ := os.ReadFile(index); string(got) != publishingIndex {
		t.Fatalf("the index changed:\n%s", got)
	}
}
