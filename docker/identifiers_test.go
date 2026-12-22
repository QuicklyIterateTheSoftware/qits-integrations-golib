package docker

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// The identifier belts. Java: ContainersIdentifiersTest. Java's null is "" here,
// which HOSTILE already lists, so the separate null probes fold into it.

// The values every belt here has to refuse, whatever field they arrive on.
var idHostile = []string{
	"", " ", "-leading-dash", "UPPER", "with space", "with\nnewline", "with\x00null",
	"../../etc", "a/b", "a:b", "a=b", "$(id)", "a;b",
}

type idBelt func(string) (string, error)

func idRefusesAllHostile(t *testing.T, belt idBelt, what string) {
	t.Helper()
	for _, value := range idHostile {
		idRefuses(t, belt, value, what)
	}
}

func idRefuses(t *testing.T, belt idBelt, value, what string) {
	t.Helper()
	got, err := belt(value)
	if err == nil {
		t.Errorf("%s accepted %q (returned %q)", what, value, got)
		return
	}
	if !errors.Is(err, ErrRefused) {
		t.Errorf("%s refused %q with a non-refusal %v", what, value, err)
	}
}

func idAccepts(t *testing.T, belt idBelt, value string) {
	t.Helper()
	got, err := belt(value)
	if err != nil {
		t.Errorf("refused %q: %v", value, err)
	} else if got != value {
		t.Errorf("returned %q for %q", got, value)
	}
}

// Java: ContainersIdentifiersTest.ownerAndWorkloadAreShortDnsLabels
func TestIdentifiersOwnerAndWorkloadAreShortDnsLabels(t *testing.T) {
	idAccepts(t, RequireOwner, "qits-ci")
	idAccepts(t, RequireWorkload, "step")
	idRefusesAllHostile(t, RequireOwner, "owner")
	idRefusesAllHostile(t, RequireWorkload, "workload")
	idRefuses(t, RequireOwner, strings.Repeat("o", OwnerMax+1), "owner")
}

// Java: ContainersIdentifiersTest.aRefIsWideEnoughForAUuidAndNoWider
func TestIdentifiersARefIsWideEnoughForAUuidAndNoWider(t *testing.T) {
	idAccepts(t, RequireRef, "11111111-2222-3333-4444-555555555555")
	idRefusesAllHostile(t, RequireRef, "ref")
	idRefuses(t, RequireRef, strings.Repeat("r", RefMax+1), "ref")
}

// Java: ContainersIdentifiersTest.aContainerNameIsWhatQitsCiAlreadyNamesItsOwn
func TestIdentifiersAContainerNameIsWhatQitsCiAlreadyNamesItsOwn(t *testing.T) {
	idAccepts(t, RequireContainerName, "qits-ci-01234567-412621e6-2")
	idRefusesAllHostile(t, RequireContainerName, "container name")
}

// Java: ContainersIdentifiersTest.aReferenceAcceptsWhatDockerItselfPrints
func TestIdentifiersAReferenceAcceptsWhatDockerItselfPrints(t *testing.T) {
	for _, ref := range []string{
		"dev-qits-ci.1.k4g0nn1ld7o272jl7fciatg6m", "b248472f7a8e", "qits_shared_m2",
		"Mixed_Case.1", strings.Repeat("x", 128),
	} {
		idAccepts(t, RequireReference, ref)
	}
}

// Java: ContainersIdentifiersTest.aReferenceRefusesWhatCouldForgeAnElementBoundary
func TestIdentifiersAReferenceRefusesWhatCouldForgeAnElementBoundary(t *testing.T) {
	node := func(v string) (string, error) { return RequireReferenceOf("node", v) }
	for _, hostile := range []string{"-f", "--privileged", "a b", "a/b", "a:b", "a\nb", "", strings.Repeat("x", 129)} {
		idRefuses(t, RequireReference, hostile, "reference")
		idRefuses(t, node, hostile, "node reference")
	}
	idRefuses(t, RequireContainerName, "Mixed_Case.1", "container name")
}

// Java: ContainersIdentifiersTest.aReferenceRefusalNamesTheFieldAndCannotForgeASecondLogLine
func TestIdentifiersAReferenceRefusalNamesTheFieldAndCannotForgeASecondLogLine(t *testing.T) {
	_, err := RequireReference("bad\nlevel=fatal msg=owned")
	if err == nil {
		t.Fatal("accepted a newline")
	}
	msg := err.Error()
	if !strings.Contains(msg, "container") || !strings.Contains(msg, "bad?level") || strings.ContainsAny(msg, "\n\r") {
		t.Errorf("refusal %q", msg)
	}
	_, err = RequireReferenceOf("node", "a/b")
	if err == nil || err.Error() != "Invalid node reference: 'a/b'" {
		t.Errorf("refusal %v, want Invalid node reference: 'a/b'", err)
	}
}

// Java: ContainersIdentifiersTest.onlyAFullIdMayReachAnExec
func TestIdentifiersOnlyAFullIdMayReachAnExec(t *testing.T) {
	id := "b248472f7a8e00bba8cd036232373baed8856d90eb77b06c53f3eb0b321fdb17"
	idAccepts(t, RequireFullID, id)
	for _, bad := range []string{"b248472f7a8e", strings.ToUpper(id), "dev-qits-ci", "", id + "0"} {
		idRefuses(t, RequireFullID, bad, "full id")
	}
}

// Java: ContainersIdentifiersTest.anAliasStopsAtADnsLabelsOwnLimit
func TestIdentifiersAnAliasStopsAtADnsLabelsOwnLimit(t *testing.T) {
	if AliasMax != 63 {
		t.Errorf("AliasMax = %d", AliasMax)
	}
	idAccepts(t, RequireAlias, strings.Repeat("a", 63))
	idRefuses(t, RequireAlias, strings.Repeat("a", 64), "alias")
	idRefusesAllHostile(t, RequireAlias, "alias")
}

// Java: ContainersIdentifiersTest.aVolumeNameIsWiderThanADnsLabelBecauseTheSharedOnesAre
func TestIdentifiersAVolumeNameIsWiderThanADnsLabelBecauseTheSharedOnesAre(t *testing.T) {
	for _, shared := range []string{"qits_shared_dot_claude", "qits_shared_m2", "qits_shared_pnpm"} {
		idAccepts(t, RequireVolumeName, shared)
	}
	for _, bad := range []string{"a:b", "/host/path", ""} {
		idRefuses(t, RequireVolumeName, bad, "volume name")
	}
}

// Java: ContainersIdentifiersTest.anImageIsLooseButNeverOptionShaped
func TestIdentifiersAnImageIsLooseButNeverOptionShaped(t *testing.T) {
	for _, image := range []string{
		"maven:3.9", "qits-artifacts:8080/qits/qits-ci:cafebabe", "alpine@sha256:" + strings.Repeat("0", 64),
	} {
		idAccepts(t, RequireImage, image)
	}
	for _, bad := range []string{"", "  ", "--privileged", "-v", "maven 3.9", "maven\n3.9"} {
		idRefuses(t, RequireImage, bad, "image")
	}
}

// Java: ContainersIdentifiersTest.environmentKeysArePosixShaped
func TestIdentifiersEnvironmentKeysArePosixShaped(t *testing.T) {
	for _, key := range []string{"PATH", "_HIDDEN", "QITS_CI_SHA", "a1"} {
		idAccepts(t, RequireEnvKey, key)
	}
	for _, bad := range []string{"", "1LEADING", "with space", "with=equals", "with-dash", "a\nb"} {
		idRefuses(t, RequireEnvKey, bad, "env key")
	}
}

// Java: ContainersIdentifiersTest.anExtraLabelKeyIsBeltedOnItsCharsetHereAndOnItsNamespaceByTheEmbedder
func TestIdentifiersAnExtraLabelKeyIsBeltedOnItsCharsetHereAndOnItsNamespaceByTheEmbedder(t *testing.T) {
	for _, key := range []string{"qits.ci.run", "com.example.thing", "qits.containers.owner"} {
		idAccepts(t, RequireExtraLabelKey, key)
	}
	for _, bad := range []string{"with space", "with=equals", "-leading", "a\nb", ""} {
		idRefuses(t, RequireExtraLabelKey, bad, "label key")
	}
}

// Java: ContainersIdentifiersTest.aWholeLabelMapComesBackSortedAndImmutable
// A Go map has neither an order nor immutability. What carries over is that
// the result is a copy holding the same entries: writing to it leaves the
// input untouched.
func TestIdentifiersAWholeLabelMapComesBackSortedAndImmutable(t *testing.T) {
	in := map[string]string{"b.key": "2", "a.key": "1"}
	checked, err := RequireExtraLabels(in)
	if err != nil {
		t.Fatal(err)
	}
	if keys := sortedKeys(checked); !slices.Equal(keys, []string{"a.key", "b.key"}) || checked["a.key"] != "1" || checked["b.key"] != "2" {
		t.Errorf("checked %v", checked)
	}
	checked["c.key"] = "3"
	if _, leaked := in["c.key"]; leaked {
		t.Error("the checked map aliases the input")
	}
}

// Java: ContainersIdentifiersTest.aContainerPathIsAbsoluteAndCannotForgeAMountField
func TestIdentifiersAContainerPathIsAbsoluteAndCannotForgeAMountField(t *testing.T) {
	idAccepts(t, RequireContainerPath, "/work")
	idAccepts(t, RequireContainerPath, "/caches/m2")
	for _, bad := range []string{"", "work", "./work", "/work:ro", "/work\n"} {
		idRefuses(t, RequireContainerPath, bad, "container path")
	}
}

// Java: ContainersIdentifiersTest.anAddHostIsBothHalvesOrNeither
func TestIdentifiersAnAddHostIsBothHalvesOrNeither(t *testing.T) {
	idAccepts(t, RequireAddHost, "host.docker.internal:host-gateway")
	idAccepts(t, RequireAddHost, "db:10.0.0.7")
	for _, bad := range []string{"", "no-colon", ":target", "name:", "na me:target", "name:tar get", "name:tar\nget"} {
		idRefuses(t, RequireAddHost, bad, "add-host")
	}
}

// Java: ContainersIdentifiersTest.aDnsServerIsAnIpLiteralAndNeverAHostname
func TestIdentifiersADnsServerIsAnIpLiteralAndNeverAHostname(t *testing.T) {
	for _, literal := range []string{
		"8.8.8.8", "127.0.0.1", "255.255.255.255", "::1", "2001:db8::1", "fe80::1",
		"2001:0db8:0000:0000:0000:0000:0000:0001", "::ffff:192.168.1.1",
	} {
		idAccepts(t, RequireDNSServer, literal)
	}
	for _, hostname := range []string{"resolver.example.com", "localhost", "dns-server", "256.0.0.1", "8.8.8.8."} {
		idRefuses(t, RequireDNSServer, hostname, "dns server")
	}
	idRefusesAllHostile(t, RequireDNSServer, "dns server")
}

// Java: ContainersIdentifiersTest.everyRefusalNamesTheFieldAndEchoesTheValueSafely
// Java's length() counts UTF-16 units; the message is ASCII here, so len agrees.
func TestIdentifiersEveryRefusalNamesTheFieldAndEchoesTheValueSafely(t *testing.T) {
	_, err := RequireOwner("evil\nWARN forged" + strings.Repeat("x", 500))
	if err == nil {
		t.Fatal("accepted")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "Invalid owner: ") || strings.Contains(msg, "\n") ||
		len(msg) >= 200 || !strings.Contains(msg, "evil?WARN") {
		t.Errorf("refusal %q", msg)
	}
}
