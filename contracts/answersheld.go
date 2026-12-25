package contracts

import (
	"net/http"
	"path"
	"strings"
)

// GoldenOptions.AnswersHeldElsewhere (qits-5244): a provider whose golden
// masters were recorded by other freezing rules keeps the test that replays its
// answers, and records the events it publishes with CheckGoldenMasters beside
// it. What the two share is the index and the directory, so each leaves the
// other's files alone.

// client sends the recorded requests. Where the provider's own test holds the
// answers it follows no redirect, so a recorded 303 is seen as one; every other
// replay keeps the default client it always had.
func (o GoldenOptions) client() *http.Client {
	if !o.AnswersHeldElsewhere {
		return http.DefaultClient
	}
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// see shows the freezer an answer it is not to judge, in the order the
// comparison would: the recorded response headers after the body. So the ids in
// the events are numbered as they would be without the option: one that is in
// the answer too comes first, and taking the option off later renumbers no event
// file. An answer that is no JSON, or not what the index says of it, shows
// what it can and fails nothing.
func (f *freezer) see(op goldenOperation, params map[string]string, headers http.Header, answer []byte) {
	if op.File != nil {
		v, err := parseJSON(answer)
		if err == nil && op.Frozen.ListFilteredTo != nil {
			v, err = filteredTo(v, *op.Frozen.ListFilteredTo, params)
		}
		if err == nil {
			_, _ = f.value(v)
		}
	}
	for _, name := range sortedKeys(op.ResponseHeaders) {
		f.freezeIDs(headers.Get(name))
	}
}

// holdsEvent tells whether file, in the golden-masters directory, is where the
// payload of an event goes: <state slug>/<operationId>.<Event>.json of an
// operation the index records, or events/ of the scenarios. An answer is
// <operationId>.json.
func (i goldenIndex) holdsEvent(file string) bool {
	dir, name := path.Split(strings.TrimSuffix(file, ".json"))
	dir = strings.TrimSuffix(dir, "/")
	isState := false
	for _, state := range i.States {
		if state.Slug != dir {
			continue
		}
		isState = true
		for _, op := range state.Operations {
			if event, ok := strings.CutPrefix(name, op.OperationID+"."); ok && eventFileName.MatchString(event) {
				return true
			}
		}
	}
	return !isState && dir == scenarioDir
}
