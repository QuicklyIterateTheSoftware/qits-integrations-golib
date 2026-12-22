package docker

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// The keep rules, their order, and the generous matching they rest on.
// Java: ImageKeepRulesTest.

const keepHex = "4f2a9c1e7b3d5a6f8e0c2b4d6f8a0c2e4b6d8f0a2c4e6b8d0f2a4c6e8b0d2f4a"
const keepID = "sha256:" + keepHex

var (
	keepNow = time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	keepOld = keepNow.Add(-30 * 24 * time.Hour)

	keepCI      = ImageSummary{ID: keepID, Tags: []string{"registry:8080/qits/qits-ci:cafe"}, SizeBytes: 100, CreatedAt: keepOld}
	keepDangler = ImageSummary{ID: keepID, Tags: []string{}, SizeBytes: 50, CreatedAt: keepOld}
)

func keepInputs(inUse, protectedRefs, pins, prefixes []string) ImageKeepInputs {
	return ImageKeepInputs{InUse: inUse, ProtectedRefs: protectedRefs, Pins: pins, PinPrefixes: prefixes}
}

func wantKeep(t *testing.T, want ImageKeep, image ImageSummary, in ImageKeepInputs) {
	t.Helper()
	got, ok := WhyKeep(image, in)
	if !ok || got != want {
		t.Errorf("want keep %v, got %v (kept=%v)", want, got, ok)
	}
}

func wantNoKeep(t *testing.T, image ImageSummary, in ImageKeepInputs) {
	t.Helper()
	if got, ok := WhyKeep(image, in); ok {
		t.Errorf("want no keep, got %v", got)
	}
}

// Java: ImageKeepRulesTest.anImageAContainerNamesIsKeptInUse
func TestKeepAnImageAContainerNamesIsKeptInUse(t *testing.T) {
	wantKeep(t, KeepInUse, keepCI, keepInputs([]string{"qits/qits-ci:cafe"}, nil, nil, nil))
}

// Java: ImageKeepRulesTest.anImageTheEmbedderProtectsIsKeptProtected
func TestKeepAnImageTheEmbedderProtectsIsKeptProtected(t *testing.T) {
	wantKeep(t, KeepProtected, keepCI, keepInputs(nil, []string{"qits/qits-ci:cafe"}, nil, nil))
}

// Java: ImageKeepRulesTest.aPinnedTagIsKeptPinned
func TestKeepAPinnedTagIsKeptPinned(t *testing.T) {
	wantKeep(t, KeepPinned, keepCI, keepInputs(nil, nil, []string{"qits/qits-ci:cafe"}, nil))
}

// Java: ImageKeepRulesTest.aPinPrefixKeepsTheImagePinned
func TestKeepAPinPrefixKeepsTheImagePinned(t *testing.T) {
	wantKeep(t, KeepPinned, keepCI, keepInputs(nil, nil, nil, []string{"qits/qits-ci:"}))
}

// Java: ImageKeepRulesTest.anImageCreatedAfterYoungestIsKeptTooYoung
func TestKeepAnImageCreatedAfterYoungestIsKeptTooYoung(t *testing.T) {
	fresh := ImageSummary{ID: keepID, Tags: []string{}, SizeBytes: 1, CreatedAt: keepNow}
	wantKeep(t, KeepTooYoung, fresh, ImageKeepInputs{Youngest: keepNow.Add(-time.Hour)})
}

// Java: ImageKeepRulesTest.anImageCreatedBeforeYoungestIsNotProtectedByAge
func TestKeepAnImageCreatedBeforeYoungestIsNotProtectedByAge(t *testing.T) {
	wantNoKeep(t, keepDangler, ImageKeepInputs{Youngest: keepNow.Add(-time.Hour)})
}

// Java: ImageKeepRulesTest.aNullYoungestProtectsNothingByAge
func TestKeepAZeroYoungestProtectsNothingByAge(t *testing.T) {
	fresh := ImageSummary{ID: keepID, Tags: []string{}, SizeBytes: 1, CreatedAt: keepNow}
	wantNoKeep(t, fresh, ImageKeepInputs{})
}

// Java: ImageKeepRulesTest.anImageWithNoCreationTimeReadsAsOld
func TestKeepAnImageWithNoCreationTimeReadsAsOld(t *testing.T) {
	timeless := ImageSummary{ID: keepID, Tags: []string{}, SizeBytes: 1}
	wantNoKeep(t, timeless, ImageKeepInputs{Youngest: keepNow})
}

// Java: ImageKeepRulesTest.theFirstRuleThatSpeaksWins
func TestKeepTheFirstRuleThatSpeaksWins(t *testing.T) {
	fresh := ImageSummary{ID: keepID, Tags: []string{"qits/qits-ci:cafe"}, SizeBytes: 1, CreatedAt: keepNow}
	ref := []string{"qits/qits-ci:cafe"}
	young := keepNow.Add(-time.Hour)
	wantKeep(t, KeepInUse, fresh, ImageKeepInputs{InUse: ref, ProtectedRefs: ref, Pins: ref, Youngest: young})
	wantKeep(t, KeepProtected, fresh, ImageKeepInputs{ProtectedRefs: ref, Pins: ref, Youngest: young})
	wantKeep(t, KeepPinned, fresh, ImageKeepInputs{Pins: ref, Youngest: young})
	wantKeep(t, KeepTooYoung, fresh, ImageKeepInputs{Youngest: young})
}

// Java: ImageKeepRulesTest.nothingSpeakingMeansRemovalDanglingOrUnpinned
func TestKeepNothingSpeakingMeansRemovalDanglingOrUnpinned(t *testing.T) {
	wantNoKeep(t, keepDangler, ImageKeepInputs{})
	wantNoKeep(t, keepCI, ImageKeepInputs{})
	if got := RemovalOf(keepDangler); got != RemovalDangling {
		t.Errorf("dangler: got %v", got)
	}
	if got := RemovalOf(keepCI); got != RemovalUnpinned {
		t.Errorf("ci: got %v", got)
	}
}

// Java: ImageKeepRulesTest.aReferenceMatchesAnExactTag
func TestKeepAReferenceMatchesAnExactTag(t *testing.T) {
	for _, ref := range []string{"registry:8080/qits/qits-ci:cafe", "  registry:8080/qits/qits-ci:cafe  "} {
		if !ImageReferences(keepCI, ref) {
			t.Errorf("%q should match", ref)
		}
	}
}

// Java: ImageKeepRulesTest.aReferenceMatchesWithTheRegistryHostOnEitherSide
func TestKeepAReferenceMatchesWithTheRegistryHostOnEitherSide(t *testing.T) {
	if !ImageReferences(keepCI, "qits/qits-ci:cafe") {
		t.Error("short reference against a long tag should match")
	}
	shortTag := ImageSummary{ID: keepID, Tags: []string{"qits/qits-ci:cafe"}, SizeBytes: 1, CreatedAt: keepOld}
	if !ImageReferences(shortTag, "registry:8080/qits/qits-ci:cafe") {
		t.Error("long reference against a short tag should match")
	}
}

// Java: ImageKeepRulesTest.aReferenceDoesNotMatchAPartialName
func TestKeepAReferenceDoesNotMatchAPartialName(t *testing.T) {
	if ImageReferences(keepCI, "ci:cafe") {
		t.Error("ci:cafe should not match")
	}
	if ImageReferences(keepCI, "qits/qits-ci:caf") {
		t.Error("qits/qits-ci:caf should not match")
	}
	// any whole path segment after a slash is a match: the tolerance is in the keeping direction
	if !ImageReferences(keepCI, "qits-ci:cafe") {
		t.Error("qits-ci:cafe should match")
	}
}

// Java: ImageKeepRulesTest.aBlankOrNullReferenceMatchesNothing
func TestKeepABlankReferenceMatchesNothing(t *testing.T) {
	for _, ref := range []string{"", "   "} {
		if ImageReferences(keepCI, ref) {
			t.Errorf("%q should match nothing", ref)
		}
	}
}

// Java: ImageKeepRulesTest.aHexIdPrefixOfTwelveOrMoreMatches
func TestKeepAHexIDPrefixOfTwelveOrMoreMatches(t *testing.T) {
	for _, ref := range []string{
		keepHex[:12],
		"sha256:" + keepHex[:20],
		keepID,
		"qits/qits-ci@sha256:" + keepHex,
		"SHA256:" + strings.ToUpper(keepHex),
	} {
		if !ImageReferences(keepDangler, ref) {
			t.Errorf("%q should match", ref)
		}
	}
}

// Java: ImageKeepRulesTest.aHexIdShorterThanTwelveDoesNotMatch
func TestKeepAHexIDShorterThanTwelveDoesNotMatch(t *testing.T) {
	if ImageReferences(keepDangler, keepHex[:11]) {
		t.Error("eleven digits should not match")
	}
}

// Java: ImageKeepRulesTest.aHexIdThisImageDoesNotStartWithDoesNotMatch
func TestKeepAHexIDThisImageDoesNotStartWithDoesNotMatch(t *testing.T) {
	if ImageReferences(keepDangler, "0123456789ab") {
		t.Error("a foreign id should not match")
	}
}

// Java: ImageKeepRulesTest.anImageWithNoIdMatchesNoHex
func TestKeepAnImageWithNoIDMatchesNoHex(t *testing.T) {
	idless := ImageSummary{Tags: []string{}, SizeBytes: 1, CreatedAt: keepOld}
	if ImageReferences(idless, keepHex[:12]) {
		t.Error("an id-less image should match no hex")
	}
}

// Java: ImageKeepRulesTest.aPinnedIdKeepsADanglingImage
func TestKeepAPinnedIDKeepsADanglingImage(t *testing.T) {
	if !ImagePinned(keepDangler, []string{keepID}, nil) {
		t.Error("a pinned id should keep the dangling image")
	}
}

// Java: ImageKeepRulesTest.aPinPrefixMatchesTheTagStartOrThePartAfterASlash
func TestKeepAPinPrefixMatchesTheTagStartOrThePartAfterASlash(t *testing.T) {
	build := ImageSummary{ID: keepID, Tags: []string{"registry:8080/qits/build-images/java:21"}, SizeBytes: 1, CreatedAt: keepOld}
	for _, prefix := range []string{"qits/build-images/", "registry:8080/", "build-images/"} {
		if !ImagePinned(build, nil, []string{prefix}) {
			t.Errorf("%q should pin", prefix)
		}
	}
	if ImagePinned(build, nil, []string{"images/"}) {
		t.Error("images/ should not pin")
	}
	if ImagePinned(keepDangler, nil, []string{"qits/"}) {
		t.Error("a dangler has no tag a prefix can pin")
	}
}

// Java: ImageKeepRulesTest.oneTagOfTwoIsEnoughForAPin
func TestKeepOneTagOfTwoIsEnoughForAPin(t *testing.T) {
	twoTags := ImageSummary{ID: keepID, Tags: []string{"qits/qits-ci:cafe", "qits/qits-ci:latest"}, SizeBytes: 1, CreatedAt: keepOld}
	if !ImagePinned(twoTags, []string{"qits/qits-ci:latest"}, nil) {
		t.Error("one tag of two should be enough")
	}
}

// Java: ImageKeepRulesTest.cleanDropsNullsAndBlanksAndStrips
func TestKeepCleanDropsBlanksAndStrips(t *testing.T) {
	if got := CleanReferences(nil); got == nil || len(got) != 0 {
		t.Errorf("nil: want an empty list, got %#v", got)
	}
	if got := CleanReferences([]string{" a ", "", "  ", "b"}); !reflect.DeepEqual([]string{"a", "b"}, got) {
		t.Errorf("got %q", got)
	}
}

// Go-only: the enum names are Java's, which is what reports carry.
func TestKeepNamesAreJavas(t *testing.T) {
	got := []string{KeepInUse.String(), KeepProtected.String(), KeepPinned.String(), KeepTooYoung.String(),
		RemovalDangling.String(), RemovalUnpinned.String()}
	want := []string{"IN_USE", "PROTECTED", "PINNED", "TOO_YOUNG", "DANGLING", "UNPINNED"}
	if !reflect.DeepEqual(want, got) {
		t.Errorf("want %q, got %q", want, got)
	}
}
