package ids

import (
	"encoding/json"
	"testing"
	"time"
)

func fixedRandom(b []byte) {
	for i := range b {
		b[i] = 0xFF
	}
}

func TestLayout(t *testing.T) {
	g := newGenerator(func() int64 { return 1_700_000_000_123 }, fixedRandom)
	u := g.Next()
	if u.Version() != 7 {
		t.Fatalf("version = %d, want 7", u.Version())
	}
	if u[8]>>6 != 0b10 {
		t.Fatalf("variant bits = %02b, want 10", u[8]>>6)
	}
	if got := u.Time(); !got.Equal(time.UnixMilli(1_700_000_000_123)) {
		t.Fatalf("time = %v", got)
	}
}

func TestMonotonicInOneMillisecondAndWhenClockStepsBack(t *testing.T) {
	clock := int64(1000)
	g := newGenerator(func() int64 { return clock }, fixedRandom)
	prev := g.Next().String()
	for i := 0; i < 5000; i++ {
		if i == 2000 {
			clock = 500 // the clock steps back
		}
		next := g.Next().String()
		if next <= prev {
			t.Fatalf("id %d not after the previous: %s <= %s", i, next, prev)
		}
		prev = next
	}
}

func TestNewIsUniqueAndOrdered(t *testing.T) {
	seen := map[UUID]bool{}
	prev := New()
	for i := 0; i < 10000; i++ {
		u := New()
		if seen[u] {
			t.Fatal("duplicate id")
		}
		seen[u] = true
		if u.String() <= prev.String() {
			t.Fatalf("not ordered: %s after %s", u, prev)
		}
		prev = u
	}
}

func TestParseRoundTrip(t *testing.T) {
	u := New()
	parsed, err := Parse(u.String())
	if err != nil || parsed != u {
		t.Fatalf("Parse(%s) = %s, %v", u, parsed, err)
	}
	if _, err := Parse("not-a-uuid"); err == nil {
		t.Fatal("Parse accepted garbage")
	}
	if _, err := Parse("0189ABCD-0000-7000-8000-00000000000g"); err == nil {
		t.Fatal("Parse accepted a non-hex digit")
	}
	var out struct{ ID UUID }
	raw, _ := json.Marshal(struct{ ID UUID }{u})
	if err := json.Unmarshal(raw, &out); err != nil || out.ID != u {
		t.Fatalf("JSON round trip: %s, %v", raw, err)
	}
}

func TestUnmarshalTextRefusesGarbageAndKeepsTheOldValue(t *testing.T) {
	u := New()
	before := u
	if err := u.UnmarshalText([]byte("nope")); err != ErrSyntax {
		t.Fatalf("err = %v", err)
	}
	if u != before {
		t.Fatalf("value changed to %s", u)
	}
}
