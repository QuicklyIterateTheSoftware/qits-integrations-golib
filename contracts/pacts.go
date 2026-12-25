package contracts

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// DeployedPactsDirEnv names the directory the release gate fills with the
// pacts of every deployed consumer version.
const DeployedPactsDirEnv = "QITS_DEPLOYED_PACTS_DIR"

// Pact is one pact file and the interactions it holds.
type Pact struct {
	// File is the path of the pact file.
	File string
	// Consumer is the consumer's name in the file.
	Consumer string
	// Interactions are as the file holds them, in its order.
	Interactions []Interaction
}

// Interaction is one interaction of a pact file.
type Interaction struct {
	// Description is the interaction's description, which the verifier filters on.
	Description string
	// OperationID is the provider operation the interaction calls, from its
	// comments.references.qits-call.operationId; for an event interaction the
	// one that publishes the event; empty when it names none, as for an event
	// a scenario publishes (Event.Scenario).
	OperationID string
	// Event is set for an event interaction (GoldenMasters.EventPact): its
	// comments.references.qits-event and provider state.
	Event *EventReference
	// Raw is the interaction exactly as the pact file holds it.
	Raw json.RawMessage
}

// FindPacts returns the pact files against provider, sorted by path: every
// <consumer>_<provider>.json directly in each of dirs, and every one anywhere
// under deployedDir. A dir that does not exist holds none. A deployedDir that
// is set but does not exist is an error.
func FindPacts(provider string, dirs []string, deployedDir string) ([]string, error) {
	if provider == "" {
		return nil, errors.New("contracts: no provider name")
	}
	suffix := "_" + provider + ".json"
	match := func(name string) bool {
		return strings.HasSuffix(name, suffix) && len(name) > len(suffix)
	}
	found := map[string]bool{}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("contracts: listing pacts in %s: %w", dir, err)
		}
		for _, e := range entries {
			if e.Type().IsRegular() && match(e.Name()) {
				found[filepath.Join(dir, e.Name())] = true
			}
		}
	}
	if deployedDir != "" {
		info, err := os.Stat(deployedDir)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("contracts: %s names %s, which is not a directory; a gate told to verify deployed pacts and given none must fail, not pass", DeployedPactsDirEnv, deployedDir)
		}
		err = filepath.WalkDir(deployedDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type().IsRegular() && match(d.Name()) {
				found[path] = true
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("contracts: walking deployed pacts in %s: %w", deployedDir, err)
		}
	}
	files := make([]string, 0, len(found))
	for f := range found {
		files = append(files, f)
	}
	sort.Strings(files)
	return files, nil
}

// ReadPact reads a pact file: its consumer and its interactions (HTTP
// "interactions" and message "messages").
func ReadPact(file string) (Pact, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return Pact{}, fmt.Errorf("contracts: reading the pact %s: %w", file, err)
	}
	var doc struct {
		Consumer struct {
			Name string `json:"name"`
		} `json:"consumer"`
		Interactions []json.RawMessage `json:"interactions"`
		Messages     []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Pact{}, fmt.Errorf("contracts: the pact %s is not JSON: %w", file, err)
	}
	if doc.Consumer.Name == "" {
		return Pact{}, fmt.Errorf("contracts: the pact %s names no consumer", file)
	}
	pact := Pact{File: file, Consumer: doc.Consumer.Name}
	for _, r := range append(doc.Interactions, doc.Messages...) {
		var i struct {
			Description    string `json:"description"`
			ProviderStates []struct {
				Name string `json:"name"`
			} `json:"providerStates"`
			Comments struct {
				References map[string]map[string]any `json:"references"`
			} `json:"comments"`
		}
		if err := json.Unmarshal(r, &i); err != nil {
			return Pact{}, fmt.Errorf("contracts: an interaction in %s is not an object: %w", file, err)
		}
		op, _ := i.Comments.References["qits-call"]["operationId"].(string)
		interaction := Interaction{Description: i.Description, OperationID: op, Raw: r}
		if ref, ok := i.Comments.References[eventReference]; ok {
			event := &EventReference{Occurrence: 1}
			event.Event, _ = ref["event"].(string)
			event.OperationID, _ = ref["operationId"].(string)
			event.Scenario, _ = ref["scenario"].(string)
			event.Listener, _ = ref["listener"].(string)
			if n, err := strconv.Atoi(fmt.Sprint(ref["occurrence"])); err == nil {
				event.Occurrence = n
			}
			if len(i.ProviderStates) > 0 {
				event.State = i.ProviderStates[0].Name
			}
			interaction.Event = event
			if op == "" {
				interaction.OperationID = event.OperationID
			}
		}
		pact.Interactions = append(pact.Interactions, interaction)
	}
	return pact, nil
}

// singlePact writes a copy of the pact file that holds only its n-th
// interaction (in ReadPact's order: interactions, then messages) into dir,
// under the file's own name, and returns its path. The verifier reads a whole
// pact file for every run, so verifying a large pact one interaction at a time
// from the file itself costs the file's size each time.
func singlePact(file string, n int, dir string) (string, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("contracts: reading the pact %s: %w", file, err)
	}
	doc := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("contracts: the pact %s is not JSON: %w", file, err)
	}
	for _, key := range []string{"interactions", "messages"} {
		list, ok := doc[key]
		if !ok {
			continue
		}
		var entries []json.RawMessage
		if err := json.Unmarshal(list, &entries); err != nil {
			return "", fmt.Errorf("contracts: %s of the pact %s is not a list: %w", key, file, err)
		}
		kept := []json.RawMessage{}
		if n >= 0 && n < len(entries) {
			kept = append(kept, entries[n])
		}
		n -= len(entries)
		if doc[key], err = json.Marshal(kept); err != nil {
			return "", err
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, filepath.Base(file))
	if err := os.WriteFile(path, out, 0o644); err != nil {
		return "", fmt.Errorf("contracts: writing the pact of one interaction: %w", err)
	}
	return path, nil
}
