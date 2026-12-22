package docker

import (
	"errors"
	"maps"
	"strings"
	"testing"
)

// The label namespace. Java: LabelNamespaceTest. A Go map has no order, so the
// Java "in today's order" assertions check only the content here. The order
// that reaches docker is the caller's: argv renders labels by sorted key.

var lnCS = MustLabelNamespace("qits.containers.")

func lnMap(t *testing.T, want, got map[string]string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	if !maps.Equal(want, got) {
		t.Errorf("map\n got %v\nwant %v", got, want)
	}
}

func lnRefusedWith(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("accepted, want %q", want)
	}
	if !errors.Is(err, ErrRefused) || err.Error() != want {
		t.Errorf("refusal %q, want %q", err, want)
	}
}

// Java: LabelNamespaceTest.thePrefixHasAtLeastTwoSegmentsAndATrailingDot
// (Java's null prefix is covered by "".)
func TestLabelNamespaceThePrefixHasAtLeastTwoSegmentsAndATrailingDot(t *testing.T) {
	for _, accepted := range []string{"qits.containers.", "qits.workspaces.runner.", "a.b.", "qits-x.front-desk1."} {
		ns, err := NewLabelNamespace(accepted)
		if err != nil || ns.Prefix() != accepted {
			t.Errorf("%q: %q, %v", accepted, ns.Prefix(), err)
		}
	}
	for _, refused := range []string{
		"qits.", "Qits.x.", "qits.containers", "", ".qits.containers.", "qits..containers.",
		"1qits.containers.", "qits.containers..", "qits.con tainers.", "qits.containers.\n",
	} {
		_, err := NewLabelNamespace(refused)
		if err == nil {
			t.Errorf("namespace accepted %q", refused)
			continue
		}
		if !errors.Is(err, ErrRefused) || !strings.HasPrefix(err.Error(), "Invalid label namespace: ") ||
			strings.Contains(err.Error(), "\n") {
			t.Errorf("refusal %q", err)
		}
	}
}

// Java: LabelNamespaceTest.aKeyIsThePrefixAndABeltedSuffix (null is covered by "")
func TestLabelNamespaceAKeyIsThePrefixAndABeltedSuffix(t *testing.T) {
	if k, err := lnCS.Key("buildkit.config"); err != nil || k != "qits.containers.buildkit.config" {
		t.Errorf("key %q, %v", k, err)
	}
	if k, err := MustLabelNamespace("qits.workspaces.runner.").Key("item"); err != nil || k != "qits.workspaces.runner.item" {
		t.Errorf("key %q, %v", k, err)
	}
	for _, refused := range []string{"", "Upper", ".lead", "trail.", "a..b", "a=b", "a b", "-x"} {
		if k, err := lnCS.Key(refused); err == nil {
			t.Errorf("suffix accepted %q as %q", refused, k)
		}
	}
}

// Java: LabelNamespaceTest.theNamedKeysAreTodaysUnderCsNamespace
func TestLabelNamespaceTheNamedKeysAreTodaysUnderCsNamespace(t *testing.T) {
	for got, want := range map[string]string{
		lnCS.Managed():   "qits.containers.managed",
		lnCS.Owner():     "qits.containers.owner",
		lnCS.Workload():  "qits.containers.workload",
		lnCS.Ref():       "qits.containers.ref",
		lnCS.Row():       "qits.containers.row",
		lnCS.Instance():  "qits.containers.instance",
		ManagedContainer: "container",
		ManagedVolume:    "volume",
	} {
		if got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// Java: LabelNamespaceTest.forContainerIsTodaysMapInTodaysOrder (content only)
func TestLabelNamespaceForContainerIsTodaysMap(t *testing.T) {
	got, err := lnCS.ForContainer("qits-ci", "step", "run-1", "row-1", "instance-1")
	lnMap(t, map[string]string{
		"qits.containers.managed":  "container",
		"qits.containers.owner":    "qits-ci",
		"qits.containers.workload": "step",
		"qits.containers.ref":      "run-1",
		"qits.containers.row":      "row-1",
		"qits.containers.instance": "instance-1",
	}, got, err)
}

// Java: LabelNamespaceTest.forOwnerVolumeIsTodaysMapInTodaysOrder (content only)
func TestLabelNamespaceForOwnerVolumeIsTodaysMap(t *testing.T) {
	got, err := lnCS.ForOwnerVolume("qits-workspaces")
	lnMap(t, map[string]string{
		"qits.containers.managed": "volume",
		"qits.containers.owner":   "qits-workspaces",
	}, got, err)
}

// Java: LabelNamespaceTest.forVolumeIsTodaysMapInTodaysOrder (content only)
func TestLabelNamespaceForVolumeIsTodaysMap(t *testing.T) {
	got, err := lnCS.ForVolume("qits-ci", "workspace", "ws-1")
	lnMap(t, map[string]string{
		"qits.containers.managed":  "volume",
		"qits.containers.owner":    "qits-ci",
		"qits.containers.workload": "workspace",
		"qits.containers.ref":      "ws-1",
	}, got, err)
}

// Java: LabelNamespaceTest.theForMapsKeepTodaysValueBelts
func TestLabelNamespaceTheForMapsKeepTodaysValueBelts(t *testing.T) {
	refused := func(what string, _ map[string]string, err error) {
		t.Helper()
		if err == nil {
			t.Errorf("%s accepted", what)
		}
	}
	m, err := lnCS.ForContainer("qits ci\n--privileged", "step", "r", "r", "i")
	refused("owner", m, err)
	m, err = lnCS.ForContainer("qits-ci", "step", "../../etc", "r", "i")
	refused("ref", m, err)
	m, err = lnCS.ForContainer("qits-ci", "Step", "r", "r", "i")
	refused("workload", m, err)
	m, err = lnCS.ForContainer("qits-ci", "step", "r", "r", "a:b")
	refused("instance", m, err)
	m, err = lnCS.ForOwnerVolume("UPPER")
	refused("owner volume", m, err)
	m, err = lnCS.ForVolume("qits-ci", "w", "a/b")
	refused("volume ref", m, err)
}

// Java: LabelNamespaceTest.aRunnerNamespaceLabelsWithItsOwnPrefix
func TestLabelNamespaceARunnerNamespaceLabelsWithItsOwnPrefix(t *testing.T) {
	got, err := MustLabelNamespace("qits.workspaces.runner.").ForOwnerVolume("qits-workspaces")
	lnMap(t, map[string]string{
		"qits.workspaces.runner.managed": "volume",
		"qits.workspaces.runner.owner":   "qits-workspaces",
	}, got, err)
}

// Java: LabelNamespaceTest.ownsIsACaseInsensitivePrefixMatch (owns(null) is owns(""))
func TestLabelNamespaceOwnsIsACaseInsensitivePrefixMatch(t *testing.T) {
	for key, want := range map[string]bool{
		"qits.containers.owner":    true,
		"QITS.CONTAINERS.x":        true,
		"Qits.Containers.anything": true,
		"qits.containersfoo":       false,
		"qits.workspace":           false,
		"qits.workspaces.runner.x": false,
		"":                         false,
	} {
		if lnCS.Owns(key) != want {
			t.Errorf("Owns(%q) = %v", key, !want)
		}
	}
}

// Java: LabelNamespaceTest.anOwnerLabelInsideTheNamespaceIsRefusedWithTodaysMessage
func TestLabelNamespaceAnOwnerLabelInsideTheNamespaceIsRefusedWithTodaysMessage(t *testing.T) {
	_, err := lnCS.RequireOwnerLabels(map[string]string{"qits.containers.owner": "somebody-else"})
	lnRefusedWith(t, err,
		"Invalid label key (the qits.containers.namespace is this service's): 'qits.containers.owner'")
	_, err = lnCS.RequireOwnerLabels(map[string]string{"QITS.CONTAINERS.x": "v"})
	lnRefusedWith(t, err,
		"Invalid label key (the qits.containers.namespace is this service's): 'QITS.CONTAINERS.x'")
}

// Java: LabelNamespaceTest.theRefusalNamesTheEmbeddersOwnPrefix
func TestLabelNamespaceTheRefusalNamesTheEmbeddersOwnPrefix(t *testing.T) {
	runner := MustLabelNamespace("qits.workspaces.runner.")
	_, err := runner.RequireOwnerLabels(map[string]string{"qits.workspaces.runner.item": "1"})
	lnRefusedWith(t, err,
		"Invalid label key (the qits.workspaces.runner.namespace is this service's): 'qits.workspaces.runner.item'")
	got, err := runner.RequireOwnerLabels(map[string]string{"qits.containers.owner": "x"})
	lnMap(t, map[string]string{"qits.containers.owner": "x"}, got, err)
}

// Java: LabelNamespaceTest.ownerLabelsOutsideTheNamespaceAreAcceptedSortedAndImmutable
// Java's null value is "" in a Go map already; order and immutability have no
// Go map counterpart, so the copy is checked not to alias the input instead.
func TestLabelNamespaceOwnerLabelsOutsideTheNamespaceAreAccepted(t *testing.T) {
	extra := map[string]string{"qits.workspaces.runner.x": "3", "qits.workspace": "1", "qits.project": ""}
	checked, err := lnCS.RequireOwnerLabels(extra)
	lnMap(t, map[string]string{"qits.workspaces.runner.x": "3", "qits.workspace": "1", "qits.project": ""}, checked, err)
	checked["a.b"] = "c"
	if _, leaked := extra["a.b"]; leaked {
		t.Error("the checked map aliases the input")
	}
	for _, empty := range []map[string]string{nil, {}} {
		got, err := lnCS.RequireOwnerLabels(empty)
		if err != nil || len(got) != 0 {
			t.Errorf("RequireOwnerLabels(%v) = %v, %v", empty, got, err)
		}
	}
}

// Java: LabelNamespaceTest.theCharsetBeltStillRunsOnOwnerLabels
func TestLabelNamespaceTheCharsetBeltStillRunsOnOwnerLabels(t *testing.T) {
	_, err := lnCS.RequireOwnerLabels(map[string]string{"with=equals": "v"})
	lnRefusedWith(t, err, "Invalid label key: 'with=equals'")
}
