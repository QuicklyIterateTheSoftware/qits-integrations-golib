package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

// parse is the root of an OpenAPI 3 document, its aliases resolved.
func parse(doc []byte) (*yaml.Node, error) {
	var file yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(doc))
	if err := dec.Decode(&file); err != nil {
		return nil, err
	}
	// Decoding into a value finds what a tree does not: a key given twice, an
	// alias inside its own anchor.
	var all any
	if err := file.Decode(&all); err != nil {
		return nil, err
	}
	if err := dec.Decode(&yaml.Node{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("the file holds more than one document")
	}
	root := file.Content[0]
	resolve(root)
	if v := str(get(root, "openapi")); !strings.HasPrefix(v, "3.") {
		return nil, fmt.Errorf("openapi is %q, and only version 3 is read", v)
	}
	return root, nil
}

func resolve(n *yaml.Node) {
	for i, c := range n.Content {
		if c.Kind == yaml.AliasNode {
			n.Content[i] = c.Alias
		}
		resolve(n.Content[i])
	}
}

// get is m's value under key; nil when m is no map or lacks it.
func get(m *yaml.Node, key string) *yaml.Node {
	for k, v := range pairs(m) {
		if k == key {
			return v
		}
	}
	return nil
}

// pairs are m's keys and values in the document's order.
func pairs(m *yaml.Node) func(yield func(string, *yaml.Node) bool) {
	return func(yield func(string, *yaml.Node) bool) {
		if m == nil || m.Kind != yaml.MappingNode {
			return
		}
		for i := 0; i+1 < len(m.Content); i += 2 {
			if !yield(m.Content[i].Value, m.Content[i+1]) {
				return
			}
		}
	}
}

// items are the elements of a list.
func items(n *yaml.Node) []*yaml.Node {
	if n == nil || n.Kind != yaml.SequenceNode {
		return nil
	}
	return n.Content
}

func str(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode {
		return ""
	}
	return n.Value
}

// same reports whether a and b say the same.
func same(a, b *yaml.Node) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Kind == b.Kind && a.Tag == b.Tag && a.Value == b.Value && slices.EqualFunc(a.Content, b.Content, same)
}

// only is an error naming a key of n that is not among keys. Extensions pass.
func only(n *yaml.Node, keys ...string) error {
	for k := range pairs(n) {
		if !slices.Contains(keys, k) && !strings.HasPrefix(k, "x-") {
			return fmt.Errorf("has %s, which is not understood here", k)
		}
	}
	return nil
}

var initialisms = map[string]string{"id": "ID", "ip": "IP", "url": "URL", "ttl": "TTL", "api": "API", "http": "HTTP", "json": "JSON", "uuid": "UUID"}

// exported is s as an exported Go name: peerId is PeerID, TIMED_OUT TimedOut.
func exported(s string) string {
	var words []string
	var word []rune
	end := func() {
		if len(word) > 0 {
			words, word = append(words, string(word)), nil
		}
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			end()
			continue
		}
		if unicode.IsUpper(r) && len(word) > 0 && !unicode.IsUpper(word[len(word)-1]) {
			end()
		}
		word = append(word, r)
	}
	end()
	var out strings.Builder
	shouted := s == strings.ToUpper(s)
	for _, w := range words {
		if i, ok := initialisms[strings.ToLower(w)]; ok {
			out.WriteString(i)
			continue
		}
		if shouted {
			w = strings.ToLower(w)
		}
		r := []rune(w)
		out.WriteString(string(unicode.ToUpper(r[0])) + string(r[1:]))
	}
	return out.String()
}

// comment is text as comment lines.
func comment(text string) string {
	var out strings.Builder
	line := "//"
	for _, w := range strings.Fields(text) {
		if line != "//" && len(line)+len(w) > 93 {
			out.WriteString(line + "\n")
			line = "//"
		}
		line += " " + w
	}
	if line != "//" {
		out.WriteString(line + "\n")
	}
	return out.String()
}
