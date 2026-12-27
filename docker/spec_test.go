package docker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// The spec types. Java: VolumeViewTest, ContainerSpecShapeTest, and the
// UserNamespaces cases of DockerArgvTest. A Java record checks its fields in
// the constructor; Go checks them in Validate, so `assertThrows(new X(...))`
// becomes X{...}.Validate() returning a refusal.

func spRefused(t *testing.T, err error, prefix, what string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s accepted", what)
		return
	}
	if !errors.Is(err, ErrRefused) || !strings.HasPrefix(err.Error(), prefix) {
		t.Errorf("%s: refusal %q, want one starting %q", what, err, prefix)
	}
}

// Java: VolumeViewTest.spellsEachCombinationOfTheTwoOptions
func TestVolumeViewSpellsEachCombinationOfTheTwoOptions(t *testing.T) {
	for _, c := range []struct {
		view VolumeView
		want string
	}{
		{VolumeView{VolumeName: "qits_git", ContainerPath: "/mirror"},
			"type=volume,source=qits_git,target=/mirror"},
		{VolumeViewReadOnly("qits_git", "", "/mirror"),
			"type=volume,source=qits_git,target=/mirror,readonly"},
		{VolumeView{VolumeName: "qits_git", Subpath: "repos/a.git/objects", ContainerPath: "/mirror"},
			"type=volume,source=qits_git,target=/mirror,volume-subpath=repos/a.git/objects"},
		{VolumeViewReadOnly("qits_git", "repos/a.git/objects", "/mirror"),
			"type=volume,source=qits_git,target=/mirror,readonly,volume-subpath=repos/a.git/objects"},
	} {
		if err := c.view.Validate(); err != nil {
			t.Errorf("%+v: %v", c.view, err)
		}
		if got := c.view.Spelling(); got != c.want {
			t.Errorf("spelling %q, want %q", got, c.want)
		}
	}
}

// Java: VolumeViewTest.aNullOrEmptySubpathIsTheWholeVolume
// Java's null and "" are both "" in Go: one case.
func TestVolumeViewAnEmptySubpathIsTheWholeVolume(t *testing.T) {
	v := VolumeView{VolumeName: "v", ContainerPath: "/m", ReadOnly: true}
	if err := v.Validate(); err != nil || v.Subpath != "" {
		t.Errorf("subpath %q, %v", v.Subpath, err)
	}
	if strings.Contains(v.Spelling(), "volume-subpath") {
		t.Errorf("spelling %q", v.Spelling())
	}
}

// Java: VolumeViewTest.acceptsDotNamesInsideASegment
func TestVolumeViewAcceptsDotNamesInsideASegment(t *testing.T) {
	for _, sub := range []string{".git/objects", "a..b"} {
		v := VolumeViewReadOnly("v", sub, "/m")
		if err := v.Validate(); err != nil || v.Subpath != sub {
			t.Errorf("%q: %v", sub, err)
		}
	}
}

// Java: VolumeViewTest.refusesASubpathThatLeavesTheVolumeOrForgesAField
// (requireVolumeSubpath(null) is RequireVolumeSubpath("") here.)
func TestVolumeViewRefusesASubpathThatLeavesTheVolumeOrForgesAField(t *testing.T) {
	for _, bad := range []string{
		"/abs", "a/", "a//b", "..", "a/../b", ".", "./a", "a/.", "a,readonly=false", "a\"b",
		"a b", "a\nb", "a:b", "a=b", strings.Repeat("x", NameMax*2+1),
	} {
		spRefused(t, VolumeViewReadOnly("v", bad, "/m").Validate(), "Invalid volume subpath: ", bad)
	}
	if _, err := RequireVolumeSubpath(""); err == nil {
		t.Error("RequireVolumeSubpath accepted \"\"")
	}
}

// Java: VolumeViewTest.refusesATargetOrVolumeThatForgesAField
// (the null target and volume are "" here, covered by "" in the volume list
// and checked once for the target.)
func TestVolumeViewRefusesATargetOrVolumeThatForgesAField(t *testing.T) {
	for _, bad := range []string{"relative", "/a,readonly=false", "/a\"b", "/a:b", "/a\nb"} {
		spRefused(t, VolumeViewReadOnly("v", "", bad).Validate(), "Invalid container path: ", bad)
	}
	if err := VolumeViewReadOnly("v", "", "").Validate(); err == nil {
		t.Error("an empty target accepted")
	}
	for _, bad := range []string{"a,b", "/host", "a/b", "", "-a"} {
		if err := VolumeViewReadOnly(bad, "", "/m").Validate(); err == nil {
			t.Errorf("volume %q accepted", bad)
		}
	}
}

// specFrozen is Java's ContainerSpecShapeTest.FROZEN: the record's components,
// in name and order.
var specFrozen = []string{
	"image", "entrypoint", "args", "env", "extraLabels", "network", "aliases", "addHosts",
	"volumeMounts", "sharedMounts", "hostDockerSocket", "security", "pullPolicy", "explicitName",
	"user", "init", "dns", "extraNetworks", "devices", "groupAdd",
	"shmSize", "tmpfs",
}

// spJavaName maps a Go field name to the Java component it ports: the first
// letter lowered, and an initialism (DNS) lowered whole.
func spJavaName(field string) string {
	if strings.ToUpper(field) == field {
		return strings.ToLower(field)
	}
	r, size := utf8.DecodeRuneInString(field)
	return string(unicode.ToLower(r)) + field[size:]
}

// Java: ContainerSpecShapeTest.theComponentsAreFrozenInNameAndOrder
// The fields of ContainerSpec mirror Java's frozen components, so a spec
// hash an embedder computes over either names the same properties in the
// same order. A new field goes at the end, after the embedder's fingerprint
// elides it (qits-1991 added dns and extraNetworks, qits-4169 devices and groupAdd,
// qits-5317 shmSize, qits-5474 tmpfs).
func TestContainerSpecTheComponentsAreFrozenInNameAndOrder(t *testing.T) {
	typ := reflect.TypeOf(ContainerSpec{})
	var actual []string
	for i := range typ.NumField() {
		actual = append(actual, spJavaName(typ.Field(i).Name))
	}
	if !slices.Equal(specFrozen, actual) {
		t.Errorf("ContainerSpec's fields are frozen\n got %q\nwant %q", actual, specFrozen)
	}
}

// Java: DockerArgvTest.userNamespacesTakeOnlyWhatTheyCanRender
// Java's null AppArmor profile is "" here, so Java's refusal of an empty
// profile has no Go counterpart: "" is the host without AppArmor.
func TestUserNamespacesTakeOnlyWhatTheyCanRender(t *testing.T) {
	for _, path := range []string{"", "rel/p.json", "/a/../b.json", "/a b.json", "/a,b", "/x/.."} {
		spRefused(t, UserNamespaces{SeccompProfilePath: path, GID: 1}.Validate(),
			"Invalid seccomp profile path: ", path)
	}
	for _, profile := range []string{"a b", "-x", "a,b", "x=y"} {
		spRefused(t, UserNamespaces{SeccompProfilePath: "/p.json", AppArmorProfile: profile, GID: 1}.Validate(),
			"Invalid AppArmor profile: ", profile)
	}
	spRefused(t, UserNamespaces{SeccompProfilePath: "/p.json", GID: 0}.Validate(), "Invalid gid: 0", "gid 0")
	for _, ok := range []UserNamespaces{
		{SeccompProfilePath: "/state/p.json", GID: 1},
		{SeccompProfilePath: "/p.json", AppArmorProfile: "unconfined", GID: 1},
	} {
		if err := ok.Validate(); err != nil {
			t.Errorf("%+v: %v", ok, err)
		}
	}
}

// Java: DockerArgvTest.theSeccompProfileIsTheDefaultPlusFiveRules
// Also pins the embedded file byte for byte to the Java constant it was
// extracted from, and that it parses as JSON.
func TestSeccompProfileIsTheDefaultPlusFiveRules(t *testing.T) {
	profile := SeccompProfile
	sum := sha256.Sum256([]byte(profile))
	if got := hex.EncodeToString(sum[:]); got != "09f2c485419b1c04b4cc45a6c6dc670b235aa4132c8f542e22c8822394281f3e" {
		t.Errorf("seccomp-userns.json sha256 %s: it is no longer the Java constant", got)
	}
	if !json.Valid([]byte(profile)) {
		t.Error("the profile is not valid JSON")
	}
	if !strings.HasPrefix(profile, `{"defaultAction":"SCMP_ACT_ERRNO"`) {
		t.Errorf("profile starts %q", profile[:40])
	}
	at := strings.Index(profile, `{"names":["clone"],"action":"SCMP_ACT_ALLOW","args":[{"index":0,"value":1610612736`)
	if at < 0 {
		t.Fatal("no clone rule")
	}
	tail := profile[at:]
	for _, rule := range []string{
		`{"names":["unshare"],"action":"SCMP_ACT_ALLOW","args":[{"index":0,"value":1610612736,"valueTwo":0,"op":"SCMP_CMP_MASKED_EQ"}]`,
		`{"names":["setns"],"action":"SCMP_ACT_ALLOW","args":[{"index":1,"value":1610612736,"valueTwo":0,"op":"SCMP_CMP_MASKED_EQ"}]`,
		`{"names":["mount","umount2","pivot_root","sethostname"],"action":"SCMP_ACT_ALLOW"`,
		`{"names":["keyctl","add_key","request_key"],"action":"SCMP_ACT_ERRNO","errnoRet":38`,
	} {
		if !strings.Contains(tail, rule) {
			t.Errorf("the tail lacks %s", rule)
		}
	}
	if !slices.Equal(SeccompAdded, []string{"mount", "umount2", "pivot_root", "sethostname"}) {
		t.Errorf("SeccompAdded %q", SeccompAdded)
	}
}
