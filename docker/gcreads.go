package docker

// Reading what the garbage collection's docker calls print: pure functions,
// no I/O, no daemon. Java: eu.wohlben.qits.containers.driver.DockerGcReads,
// plus the records of ContainersDriver it answers with.
//
// Docker prints sizes for people and the runner needs numbers: 308.3GB,
// 262.1kB, 0B. humanBytes is the one reader of all of them, and it answers 0
// for anything it cannot read, because a size that could not be parsed must
// not become a large number somebody's threshold acts on.

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// UsageLine is one store's line of `docker system df`: how many, how many are
// in use, how big, how much is reclaimable. The zero value is Java's
// UsageLine.EMPTY: a store docker printed no line for.
//
// Java: ContainersDriver.UsageLine
type UsageLine struct {
	Count, Active, SizeBytes, ReclaimableBytes int64
}

// DiskUsage is the four stores `docker system df` reports on.
//
// Java: ContainersDriver.DiskUsage
type DiskUsage struct {
	Images, Containers, Volumes, BuildCache UsageLine
}

// ImageSummary is one local image, with every repository:tag that names it
// folded onto its id. An image with no tags is a dangling one; that is the
// whole definition, so "dangling" is not a field. A zero CreatedAt is Java's
// null: a creation time that would not read.
//
// Java: ContainersDriver.ImageSummary
type ImageSummary struct {
	ID        string
	Tags      []string
	SizeBytes int64
	CreatedAt time.Time
}

// VolumeUsage is one local volume's line of `docker system df -v`
// (qits-3677): its name, its size in bytes and how many containers reference
// it. VolumeUsageUnknown marks a value docker did not have; never 0, because
// an empty volume and an unmeasured one are different statements.
//
// Java: ContainersDriver.VolumeUsage
type VolumeUsage struct {
	Name             string
	SizeBytes, Links int64
}

// VolumeUsageUnknown is a size or link count docker did not report.
//
// Java: ContainersDriver.VolumeUsage.UNKNOWN
const VolumeUsageUnknown int64 = -1

// VolumeDetail is a volume's labels and when docker made it. A zero CreatedAt
// is Java's null.
//
// Java: ContainersDriver.VolumeDetail
type VolumeDetail struct {
	Name      string
	Labels    map[string]string
	CreatedAt time.Time
}

// How docker spells a value it does not have, and an image with no
// repository or no tag.
const (
	gcNoValue = "<no value>"
	gcNone    = "<none>"
)

// A human size: a number, optional space, an optional unit. Anything after it
// is ignored.
var gcSize = regexp.MustCompile(`^\s*([0-9]+(?:\.[0-9]+)?)\s*([a-zA-Z]*)`)

// The instant part of `docker image ls`'s CreatedAt:
// `2026-08-18 04:46:43 +0200 CEST`. The trailing zone NAME is deliberately not
// read: it is ambiguous and the offset in front of it says the instant.
var gcImageCreated = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} [+-]\d{4})`)

const gcImageCreatedLayout = "2006-01-02 15:04:05 -0700"

// The lines a prune or a du summarises itself with.
var gcSummaryKeys = map[string]bool{
	"total reclaimed space": true,
	"total":                 true,
	"reclaimable":           true,
	"shared":                true,
	"private":               true,
}

// How much of a summary is carried back to a caller.
const gcSummaryMaxChars = 2000

// humanBytes reads a human size as bytes. Decimal units, because that is what
// docker prints (1kB is a thousand); the binary spellings buildkit prints in
// some versions are read too. An unreadable value is 0 rather than a guess.
// Rounded half up, as Java's Math.round.
//
// Java: DockerGcReads.bytes
func humanBytes(human string) int64 {
	m := gcSize.FindStringSubmatch(strings.TrimSpace(human))
	if m == nil {
		return 0
	}
	value, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0
	}
	return int64(math.Floor(value*gcUnit(m[2]) + 0.5))
}

// gcUnit is what one unit is worth. An unknown unit is a byte, which
// under-counts rather than over.
//
// Java: DockerGcReads.unit
func gcUnit(suffix string) float64 {
	switch strings.ToLower(suffix) {
	case "k", "kb":
		return 1e3
	case "m", "mb":
		return 1e6
	case "g", "gb":
		return 1e9
	case "t", "tb":
		return 1e12
	case "p", "pb":
		return 1e15
	case "kib":
		return 1024
	case "mib":
		return 1024 * 1024
	case "gib":
		return 1024 * 1024 * 1024
	case "tib":
		return 1024.0 * 1024 * 1024 * 1024
	default:
		return 1
	}
}

// gcCount is a count docker printed, or 0 for one it did not.
//
// Java: DockerGcReads.count
func gcCount(value string) int64 {
	n, err := strconv.ParseInt(gcPresent(value), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// ReadDiskUsage reads the four stores of `docker system df` in DockerArgv's
// DISK_USAGE_FORMAT. A store the output did not carry is an all-zero line:
// "docker printed nothing for build cache" and "the build cache is empty" are
// the same statement from a daemon that answered.
//
// Java: DockerGcReads.diskUsage
func ReadDiskUsage(output string) DiskUsage {
	lines := map[string]UsageLine{}
	for _, line := range LinesOf(output) {
		fields := strings.SplitN(line, "|", 5)
		if len(fields) < 5 {
			continue
		}
		lines[strings.ToLower(gcPresent(fields[0]))] = UsageLine{
			Count:            gcCount(fields[1]),
			Active:           gcCount(fields[2]),
			SizeBytes:        humanBytes(gcPresent(fields[3])),
			ReclaimableBytes: humanBytes(gcPresent(fields[4])),
		}
	}
	return DiskUsage{
		Images:     lines["images"],
		Containers: lines["containers"],
		Volumes:    lines["local volumes"],
		BuildCache: lines["build cache"],
	}
}

// ReadVolumeUsage reads every volume line of DockerArgv's VOLUME_USAGE_FORMAT
// (`system df -v`), in docker's order (qits-3677). The caller owns refusing an
// answer its own bound cut short; this only reads what it is given.
//
// A line with fewer than three fields, or with no name, is skipped. A name
// docker printed twice keeps its first line. A size or count docker did not
// have (N/A, -1, -1B, <no value>, anything unreadable) is VolumeUsageUnknown.
//
// Java: DockerGcReads.volumeUsage, DockerContainersDriver.readVolumeUsage
func ReadVolumeUsage(output string) []VolumeUsage {
	volumes := []VolumeUsage{}
	seen := map[string]bool{}
	for _, line := range LinesOf(output) {
		fields := strings.SplitN(line, "|", 3)
		if len(fields) < 3 {
			continue
		}
		name := gcPresent(fields[0])
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		volumes = append(volumes, VolumeUsage{
			Name:      name,
			SizeBytes: measuredBytes(fields[2]),
			Links:     measuredCount(fields[1]),
		})
	}
	return volumes
}

// measuredBytes is a human size docker measured, or VolumeUsageUnknown for
// one it did not.
//
// Java: DockerGcReads.measuredBytes
func measuredBytes(human string) int64 {
	text := gcPresent(human)
	if text == "" || strings.HasPrefix(text, "-") || !gcSize.MatchString(text) {
		return VolumeUsageUnknown
	}
	return humanBytes(text)
}

// measuredCount is a count docker measured, or VolumeUsageUnknown for one it
// did not.
//
// Java: DockerGcReads.measuredCount
func measuredCount(value string) int64 {
	n, err := strconv.ParseInt(gcPresent(value), 10, 64)
	if err != nil || n < 0 {
		return VolumeUsageUnknown
	}
	return n
}

// ReadImages reads every image of DockerArgv's IMAGE_FORMAT (`image ls`),
// with the repository:tag lines folded onto their id. Docker prints one line
// per tag; the fold is what makes "dangling" answerable at all ("no line gave
// it a tag"). Order is the listing's, which is newest first.
//
// Java: DockerGcReads.images
func ReadImages(output string) []ImageSummary {
	images := []ImageSummary{}
	index := map[string]int{}
	tagSeen := map[string]map[string]bool{}
	for _, line := range LinesOf(output) {
		fields := strings.SplitN(line, "|", 5)
		if len(fields) < 5 {
			continue
		}
		id := gcPresent(fields[0])
		if id == "" {
			continue
		}
		i, ok := index[id]
		if !ok {
			i = len(images)
			index[id] = i
			tagSeen[id] = map[string]bool{}
			images = append(images, ImageSummary{
				ID:        id,
				Tags:      []string{},
				SizeBytes: humanBytes(gcPresent(fields[4])),
				CreatedAt: imageCreatedAt(gcPresent(fields[3])),
			})
		}
		repository := gcPresent(fields[1])
		tag := gcPresent(fields[2])
		if repository != "" && repository != gcNone && tag != "" && tag != gcNone {
			ref := repository + ":" + tag
			if !tagSeen[id][ref] {
				tagSeen[id][ref] = true
				images[i].Tags = append(images[i].Tags, ref)
			}
		}
	}
	return images
}

// imageCreatedAt is when docker says the image was built, or the zero time
// for a value that would not read.
//
// Java: DockerGcReads.imageCreatedAt
func imageCreatedAt(value string) time.Time {
	m := gcImageCreated.FindStringSubmatch(strings.TrimSpace(value))
	if m == nil {
		return time.Time{}
	}
	t, err := time.Parse(gcImageCreatedLayout, m[1])
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// ReadVolumeDetail reads DockerArgv's VOLUME_DETAIL_FORMAT: the creation time
// on the first line, then one k=v label per line. A label line with no `=` is
// skipped rather than kept with an empty key.
//
// Java: DockerGcReads.volumeDetail
func ReadVolumeDetail(name, output string) VolumeDetail {
	lines := LinesOf(output)
	var createdAt time.Time
	if len(lines) > 0 {
		createdAt = volumeCreatedAt(lines[0])
	}
	labels := map[string]string{}
	for _, line := range lines[min(1, len(lines)):] {
		if split := strings.IndexByte(line, '='); split > 0 {
			labels[line[:split]] = line[split+1:]
		}
	}
	return VolumeDetail{Name: name, Labels: labels, CreatedAt: createdAt}
}

// volumeCreatedAt reads a volume's CreatedAt, RFC 3339 with an offset, or the
// zero time.
//
// Java: DockerGcReads.volumeCreatedAt
func volumeCreatedAt(value string) time.Time {
	text := gcPresent(value)
	if text == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// ReclaimedBytes is what a prune reclaimed. Two spellings, both live: docker
// up to 28 ends a builder prune with `Total reclaimed space: 1.2GB`, docker
// 29's buildx prune with `Total:` and a tab.
//
// Java: DockerGcReads.reclaimedBytes
func ReclaimedBytes(output string) int64 {
	if explicit, ok := gcSummaryValue(output, "total reclaimed space"); ok {
		return humanBytes(explicit)
	}
	total, _ := gcSummaryValue(output, "total")
	return humanBytes(total)
}

// ReclaimableBytes is what a du says a cache could give back: `Reclaimable`
// when it printed one, `Total` (the whole cache) otherwise.
//
// Java: DockerGcReads.reclaimableBytes
func ReclaimableBytes(output string) int64 {
	if reclaimable, ok := gcSummaryValue(output, "reclaimable"); ok {
		return humanBytes(reclaimable)
	}
	total, _ := gcSummaryValue(output, "total")
	return humanBytes(total)
}

// CacheSummary is the summary lines of a prune or a du, joined into one line
// with "; ". The per-record lines above them (thousands on a build host) are
// dropped. Capped at 2000 characters.
//
// Java: DockerGcReads.cacheSummary
func CacheSummary(output string) string {
	var summary []string
	for _, line := range LinesOf(output) {
		colon := strings.IndexByte(line, ':')
		if colon > 0 && gcSummaryKeys[strings.ToLower(strings.TrimSpace(line[:colon]))] {
			summary = append(summary,
				strings.TrimSpace(line[:colon])+": "+strings.TrimSpace(line[colon+1:]))
		}
	}
	joined := []rune(strings.Join(summary, "; "))
	if len(joined) > gcSummaryMaxChars {
		joined = joined[:gcSummaryMaxChars]
	}
	return string(joined)
}

// gcSummaryValue is the value of one summary line, and false when the output
// carried none.
//
// Java: DockerGcReads.summaryValue
func gcSummaryValue(output, key string) (string, bool) {
	for _, line := range LinesOf(output) {
		colon := strings.IndexByte(line, ':')
		if colon > 0 && strings.EqualFold(strings.TrimSpace(line[:colon]), key) {
			return strings.TrimSpace(line[colon+1:]), true
		}
	}
	return "", false
}

// LinesOf is the non-blank lines of an output, trimmed — what every format
// these readers read prints one of per thing. Lines split at \n, \r\n and \r,
// as Java's String.lines.
//
// Java: DockerGcReads.linesOf
func LinesOf(output string) []string {
	normalized := strings.ReplaceAll(output, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := []string{}
	for _, line := range strings.Split(normalized, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// gcPresent is a value docker really printed, or "" for one it did not: Go's
// templates print <no value> for a field the object does not carry.
//
// Java: DockerGcReads.present
func gcPresent(value string) string {
	stripped := strings.TrimSpace(value)
	if stripped == gcNoValue {
		return ""
	}
	return stripped
}
