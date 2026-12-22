package docker

import (
	"strings"
	"testing"
)

func readAll(in string) []string {
	var got []string
	procReadLines(strings.NewReader(in), func(l string) { got = append(got, l) })
	return got
}

func TestALineLongerThanTheCapIsCutMarkedAndTheRestDropped(t *testing.T) {
	long := strings.Repeat("x", 3*procMaxLine)
	got := readAll("before\n" + long + "\nafter\n")
	if len(got) != 3 {
		t.Fatalf("got %d lines, want 3", len(got))
	}
	if got[0] != "before" || got[2] != "after" {
		t.Fatalf("neighbours changed: %q, %q", got[0], got[2])
	}
	want := strings.Repeat("x", procMaxLine) + procLineCut
	if got[1] != want {
		t.Fatalf("cut line is %d bytes, want %d", len(got[1]), len(want))
	}
}

func TestAnEndlessStreamWithNoLineEndStaysBounded(t *testing.T) {
	got := readAll(strings.Repeat("y", 10*procMaxLine+5))
	if len(got) != 1 || len(got[0]) != procMaxLine+len(procLineCut) {
		t.Fatalf("got %d lines, first %d bytes", len(got), len(got[0]))
	}
}

func TestALineOfExactlyTheCapIsNotCut(t *testing.T) {
	exact := strings.Repeat("z", procMaxLine)
	got := readAll(exact + "\r\nnext")
	if len(got) != 2 || got[0] != exact || got[1] != "next" {
		t.Fatalf("got %d lines", len(got))
	}
}

func TestACutNeverSplitsARune(t *testing.T) {
	// "é" is two bytes; an odd prefix puts the cap inside one.
	got := readAll("a" + strings.Repeat("é", procMaxLine) + "\n")
	body := strings.TrimSuffix(got[0], procLineCut)
	if strings.ContainsRune(body, '�') || len(body) != procMaxLine-1 {
		t.Fatalf("cut body is %d bytes, replacement char: %v", len(body), strings.ContainsRune(body, '�'))
	}
}
