package refs

import (
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

type goldenRef struct {
	Kind  string `json:"kind"`
	Text  string `json:"text"`
	Value string `json:"value"`
}

type goldenCase struct {
	Text string      `json:"text"`
	Refs []goldenRef `json:"refs"`
}

func TestScanGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/scan.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []goldenCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 25 {
		t.Fatalf("only %d golden cases, want at least 25", len(cases))
	}
	for _, c := range cases {
		got := []goldenRef{}
		for _, r := range Scan(c.Text) {
			if c.Text[r.Start:r.End] != r.Text {
				t.Errorf("%q: offsets %d..%d do not give %q", c.Text, r.Start, r.End, r.Text)
			}
			got = append(got, goldenRef{r.Kind, r.Text, r.Value})
		}
		want := c.Refs
		if want == nil {
			want = []goldenRef{}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Scan(%q)\n got  %+v\n want %+v", c.Text, got, want)
		}
	}
}

func TestMentions(t *testing.T) {
	got := Mentions("@Desk hi @ops and @desk, `@code`, a@b.c, @ops again, @Lead.")
	want := []string{"desk", "ops", "lead"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := Mentions("nothing"); len(got) != 0 {
		t.Fatalf("got %v, want none", got)
	}
}

func TestRegisterNewKind(t *testing.T) {
	r := NewRegistry() // a fresh registry: the default one is not touched
	text := "see pr-42 and qits-1"
	if got := r.Scan(text); len(got) != 2 || got[0].Kind != KindWorkItem {
		t.Fatalf("before registering: %+v", got)
	}
	r.Register(Kind{
		Name:     "pr",
		Pattern:  regexp.MustCompile(`pr-([0-9]+)`),
		Priority: 15,
		Value:    func(m []string) string { return "#" + m[1] },
	})
	got := r.Scan(text)
	if len(got) != 2 || got[0].Kind != "pr" || got[0].Value != "#42" || got[0].Text != "pr-42" || got[1].Kind != KindWorkItem {
		t.Fatalf("got %+v", got)
	}
	// work-item (priority 10) also matches "pr-42"; a kind at 5 would lose to it.
	r.Register(Kind{Name: "pr", Pattern: regexp.MustCompile(`pr-([0-9]+)`), Priority: 5})
	if got := r.Scan(text); got[0].Kind != KindWorkItem {
		t.Fatalf("lower priority should lose: %+v", got)
	}
	r.Register(Kind{Name: "pr", Pattern: regexp.MustCompile(`pr-([0-9]+)`), Priority: 50})
	got = r.Scan(text)
	if got[0].Kind != "pr" || got[0].Value != "pr-42" {
		t.Fatalf("higher priority should win: %+v", got)
	}
	if n := len(Scan(text)); n != 2 || Scan(text)[0].Kind != KindWorkItem {
		t.Fatalf("the default registry leaked: %d refs", n)
	}
}

func TestScanInvariants(t *testing.T) {
	text := strings.Repeat("qits-1 @a qits-ci-service-rr-2 ", 20)
	refs := Scan(text)
	if len(refs) != 60 {
		t.Fatalf("got %d refs", len(refs))
	}
	for i := 1; i < len(refs); i++ {
		if refs[i].Start < refs[i-1].End {
			t.Fatalf("overlap or disorder at %d", i)
		}
	}
}
