package docker

// The image store's keep rules, as a pure decision: four reasons to keep,
// checked in order, with removal as the fall-through. The embedder reads the
// host and its own records; this only decides, so every embedder decides
// identically. Java: eu.wohlben.qits.containers.driver.gc.ImageKeepRules.
//
// The rules, in order, each one a keep:
//  1. KeepInUse: a container references it, running or not.
//  2. KeepProtected: the embedder's own records name it.
//  3. KeepPinned: a reference in Pins names it, or a tag matches one of
//     PinPrefixes.
//  4. KeepTooYoung: created after Youngest. It protects an image a CI step
//     has built and not yet pushed, which nothing else can see.
//
// Everything else is removed, RemovalDangling (no tags) or RemovalUnpinned.
//
// Matching is deliberately generous in the keeping direction: a reference
// matches an image when it equals one of its tags, when either side is the
// other with a registry host in front, or when it carries a hex id (at least
// twelve digits) this image's id starts with. Every tolerance can only move an
// image from the removed list to the kept one.

import (
	"regexp"
	"strings"
	"time"
)

// ImageKeep is why an image is kept: the first rule that spoke for it.
//
// Java: ImageKeepRules.Keep
type ImageKeep int

// The keep reasons, in the order they are checked.
const (
	KeepInUse     ImageKeep = iota + 1 // Java: Keep.IN_USE
	KeepProtected                      // Java: Keep.PROTECTED
	KeepPinned                         // Java: Keep.PINNED
	KeepTooYoung                       // Java: Keep.TOO_YOUNG
)

// String is the Java enum constant's name, which is what reports carry.
func (k ImageKeep) String() string {
	switch k {
	case KeepInUse:
		return "IN_USE"
	case KeepProtected:
		return "PROTECTED"
	case KeepPinned:
		return "PINNED"
	case KeepTooYoung:
		return "TOO_YOUNG"
	default:
		return ""
	}
}

// ImageRemoval is why an image nothing spoke for is removed.
//
// Java: ImageKeepRules.Removal
type ImageRemoval int

// The removal reasons.
const (
	RemovalDangling ImageRemoval = iota + 1 // Java: Removal.DANGLING
	RemovalUnpinned                         // Java: Removal.UNPINNED
)

// String is the Java enum constant's name.
func (r ImageRemoval) String() string {
	switch r {
	case RemovalDangling:
		return "DANGLING"
	case RemovalUnpinned:
		return "UNPINNED"
	default:
		return ""
	}
}

// ImageKeepInputs is what the embedder read before deciding.
//
// Java: ImageKeepRules.Inputs
type ImageKeepInputs struct {
	// InUse is every image reference a container (running or not) names.
	InUse []string
	// ProtectedRefs is every image reference the embedder's own records name.
	ProtectedRefs []string
	// Pins are exact references, already cleaned (CleanReferences): a tag, a
	// tag with a registry host in front of it, or an id.
	Pins []string
	// PinPrefixes are matched as a prefix of a tag or of the part after a `/`.
	PinPrefixes []string
	// Youngest is the instant an image must have been created after to be
	// kept KeepTooYoung: now - minAge. The zero time (Java null) protects
	// nothing by age.
	Youngest time.Time
}

// How a hex image id appears inside a reference, whichever shape docker
// printed it in.
var imageHexID = regexp.MustCompile(`(?:^|@|sha256:)([0-9a-f]{12,64})$`)

// The shortest id prefix a match may be made on: docker's own short form.
const imageShortID = 12

// WhyKeep is the first rule that says keep, and false for an image nothing
// spoke for.
//
// Java: ImageKeepRules.whyKeep
func WhyKeep(image ImageSummary, in ImageKeepInputs) (ImageKeep, bool) {
	if referencedByAny(image, in.InUse) {
		return KeepInUse, true
	}
	if referencedByAny(image, in.ProtectedRefs) {
		return KeepProtected, true
	}
	if ImagePinned(image, in.Pins, in.PinPrefixes) {
		return KeepPinned, true
	}
	if !in.Youngest.IsZero() && !image.CreatedAt.IsZero() && image.CreatedAt.After(in.Youngest) {
		return KeepTooYoung, true
	}
	return 0, false
}

// RemovalOf is why an image nothing kept is removed: no repository:tag names
// it, or none was pinned.
//
// Java: ImageKeepRules.removal
func RemovalOf(image ImageSummary) ImageRemoval {
	if len(image.Tags) == 0 {
		return RemovalDangling
	}
	return RemovalUnpinned
}

func referencedByAny(image ImageSummary, references []string) bool {
	for _, reference := range references {
		if ImageReferences(image, reference) {
			return true
		}
	}
	return false
}

// ImageReferences matches one reference against one image: a tag, a tag
// under a registry host (in either direction: a row asking for
// qits/qits-ci:sha names an image tagged registry:8080/qits/qits-ci:sha, and
// the other way round), or a hex id prefix.
//
// Java: ImageKeepRules.references
func ImageReferences(image ImageSummary, reference string) bool {
	ref := strings.TrimSpace(reference)
	if ref == "" {
		return false
	}
	for _, tag := range image.Tags {
		if tag == ref || strings.HasSuffix(tag, "/"+ref) || strings.HasSuffix(ref, "/"+tag) {
			return true
		}
	}
	return imageIDMatches(image.ID, ref)
}

// imageIDMatches says whether a reference carries a hex id this image's id
// starts with.
func imageIDMatches(id, reference string) bool {
	m := imageHexID.FindStringSubmatch(strings.ToLower(reference))
	if m == nil {
		return false
	}
	hex := m[1]
	own := imageHexOf(id)
	return len(hex) >= imageShortID && own != "" && strings.HasPrefix(own, hex)
}

// imageHexOf is an id with any `sha256:` in front of it taken off.
func imageHexOf(id string) string {
	value := strings.ToLower(strings.TrimSpace(id))
	if colon := strings.LastIndexByte(value, ':'); colon >= 0 {
		return value[colon+1:]
	}
	return value
}

// ImagePinned says whether the caller pinned this image. An exact entry
// matches as ImageReferences does (a sha256: entry matches the id); a prefix
// entry matches a tag that starts with it, or a tag whose part after any `/`
// does, which lets `qits/build-images/` pin everything under a registry host
// nobody wants to spell.
//
// Java: ImageKeepRules.pinned
func ImagePinned(image ImageSummary, keep, keepPrefixes []string) bool {
	for _, entry := range keep {
		if ImageReferences(image, entry) {
			return true
		}
	}
	for _, prefix := range keepPrefixes {
		for _, tag := range image.Tags {
			if strings.HasPrefix(tag, prefix) || strings.Contains(tag, "/"+prefix) {
				return true
			}
		}
	}
	return false
}

// CleanReferences is a caller's list with the blanks it may have sent taken
// out and every entry trimmed. Never nil.
//
// Java: ImageKeepRules.clean
func CleanReferences(values []string) []string {
	cleaned := []string{}
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			cleaned = append(cleaned, v)
		}
	}
	return cleaned
}
