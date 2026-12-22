package docker

import (
	"reflect"
	"testing"
	"time"
)

// Every sample here was taken off docker 29.7.2 on the platform's own host
// (DockerGcReadsTest's note), not written from the documentation.

func eqInt64(t *testing.T, what string, want, got int64) {
	t.Helper()
	if want != got {
		t.Errorf("%s: want %d, got %d", what, want, got)
	}
}

func mustTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// Java: DockerGcReadsTest.readsHumanSizesAsDecimalBytes
func TestGcReadsHumanSizesAsDecimalBytes(t *testing.T) {
	// Docker's own HumanSize is decimal: 1kB is a thousand, not 1024.
	eqInt64(t, "0B", 0, humanBytes("0B"))
	eqInt64(t, "262.1kB", 262_100, humanBytes("262.1kB"))
	eqInt64(t, "325MB", 325_000_000, humanBytes("325MB"))
	eqInt64(t, "308.3GB", 308_300_000_000, humanBytes("308.3GB"))
	eqInt64(t, "33.49GB", 33_490_000_000, humanBytes("33.49GB"))
	eqInt64(t, "286.8GB (93%)", 286_800_000_000, humanBytes("286.8GB (93%)"))
}

// Java: DockerGcReadsTest.readsTheBinarySpellingsBuildkitSometimesPrints
func TestGcReadsTheBinarySpellingsBuildkitSometimesPrints(t *testing.T) {
	eqInt64(t, "1KiB", 1024, humanBytes("1KiB"))
	eqInt64(t, "1GiB", 1_073_741_824, humanBytes("1GiB"))
}

// Java: DockerGcReadsTest.aSizeThatWillNotReadIsZeroRatherThanAGuess
func TestGcASizeThatWillNotReadIsZeroRatherThanAGuess(t *testing.T) {
	eqInt64(t, "empty (Java null)", 0, humanBytes(""))
	eqInt64(t, "<no value>", 0, humanBytes("<no value>"))
	eqInt64(t, "N/A", 0, humanBytes("N/A"))
}

// Java: DockerGcReadsTest.readsTheFourStoresOfSystemDf
func TestGcReadsTheFourStoresOfSystemDf(t *testing.T) {
	usage := ReadDiskUsage(`Images|425|18|308.3GB|286.8GB (93%)
Containers|37|18|29.9MB|262.1kB (0%)
Local Volumes|23|7|33.49GB|1.492GB (4%)
Build Cache|1877|0|302.5GB|103.5GB
`)
	eqInt64(t, "images count", 425, usage.Images.Count)
	eqInt64(t, "images active", 18, usage.Images.Active)
	eqInt64(t, "images size", 308_300_000_000, usage.Images.SizeBytes)
	eqInt64(t, "images reclaimable", 286_800_000_000, usage.Images.ReclaimableBytes)
	eqInt64(t, "containers count", 37, usage.Containers.Count)
	eqInt64(t, "docker calls them Local Volumes", 23, usage.Volumes.Count)
	eqInt64(t, "build cache count", 1877, usage.BuildCache.Count)
	eqInt64(t, "build cache reclaimable", 103_500_000_000, usage.BuildCache.ReclaimableBytes)
}

// Java: DockerGcReadsTest.aStoreDockerNamedNoLineForIsZeroAndNeverNull
func TestGcAStoreDockerNamedNoLineForIsZero(t *testing.T) {
	usage := ReadDiskUsage("Images|1|1|1GB|0B")
	if usage.BuildCache != (UsageLine{}) {
		t.Errorf("build cache: want the empty line, got %+v", usage.BuildCache)
	}
}

// Java: DockerGcReadsTest.foldsTheTagsOfOneImageOntoOneId
func TestGcFoldsTheTagsOfOneImageOntoOneID(t *testing.T) {
	images := ReadImages(`sha256:14beaf669b73a3a348fe5c82e7129f42394a933dd8b81e358e430964148397bb|registry.dev.localhost:8080/qits/qits-ci|3e501b6684b14a4ffdc0e956ef3af58e1573730b|2026-08-18 04:46:43 +0200 CEST|325MB
sha256:14beaf669b73a3a348fe5c82e7129f42394a933dd8b81e358e430964148397bb|registry.dev.localhost:8080/qits/qits-ci|latest|2026-08-18 04:46:43 +0200 CEST|325MB
`)
	if len(images) != 1 {
		t.Fatalf("want 1 image, got %d", len(images))
	}
	want := []string{
		"registry.dev.localhost:8080/qits/qits-ci:3e501b6684b14a4ffdc0e956ef3af58e1573730b",
		"registry.dev.localhost:8080/qits/qits-ci:latest",
	}
	if !reflect.DeepEqual(want, images[0].Tags) {
		t.Errorf("tags: want %q, got %q", want, images[0].Tags)
	}
	eqInt64(t, "size", 325_000_000, images[0].SizeBytes)
	if !images[0].CreatedAt.Equal(mustTime(t, "2026-08-18T02:46:43Z")) {
		t.Errorf("createdAt: got %v", images[0].CreatedAt)
	}
}

// Java: DockerGcReadsTest.anAllListingsNoneRowsAreTheDanglingImagesAndTheTaggedOnesAreUntouched
func TestGcAnAllListingsNoneRowsAreTheDanglingImages(t *testing.T) {
	// What `image ls --all` really looks like on the containerd store.
	images := ReadImages(`sha256:1111111111111111111111111111111111111111111111111111111111111111|registry:8080/qits/qits-ci|cafe|2026-08-18 04:46:43 +0200 CEST|325MB
sha256:2222222222222222222222222222222222222222222222222222222222222222|<none>|<none>|2026-08-18 04:00:52 +0200 CEST|603MB
sha256:3333333333333333333333333333333333333333333333333333333333333333|<none>|<none>|2026-08-17 03:51:02 +0200 CEST|391MB
`)
	if len(images) != 3 {
		t.Fatalf("want 3 images, got %d", len(images))
	}
	tagged, dangling := 0, 0
	for _, image := range images {
		if len(image.Tags) == 0 {
			dangling++
		} else {
			tagged++
		}
	}
	if tagged != 1 || dangling != 2 {
		t.Errorf("want 1 tagged and 2 dangling (what --all is for), got %d and %d", tagged, dangling)
	}
}

// Java: DockerGcReadsTest.anImageWithNoneInBothColumnsIsDangling
func TestGcAnImageWithNoneInBothColumnsIsDangling(t *testing.T) {
	images := ReadImages("sha256:3333333333333333333333333333333333333333333333333333333333333333|<none>|<none>|2026-08-11 17:03:01 +0200 CEST|90MB\n")
	if len(images) != 1 {
		t.Fatalf("want 1 image, got %d", len(images))
	}
	if len(images[0].Tags) != 0 {
		t.Errorf("no tag names it, that is the whole definition: got %q", images[0].Tags)
	}
}

// Java: DockerGcReadsTest.readsTheCreatedAtDockerPrintsForPeople
func TestGcReadsTheCreatedAtDockerPrintsForPeople(t *testing.T) {
	if got := imageCreatedAt("2026-08-18 04:46:43 +0200 CEST"); !got.Equal(mustTime(t, "2026-08-18T02:46:43Z")) {
		t.Errorf("got %v", got)
	}
	if got := imageCreatedAt("<no value>"); !got.IsZero() {
		t.Errorf("<no value>: want zero, got %v", got)
	}
	if got := imageCreatedAt(""); !got.IsZero() {
		t.Errorf("empty: want zero, got %v", got)
	}
}

// Java: DockerGcReadsTest.readsAVolumesTimeAndItsLabels
func TestGcReadsAVolumesTimeAndItsLabels(t *testing.T) {
	detail := ReadVolumeDetail("1a398b20", `2026-08-11T17:03:01+02:00
com.docker.volume.anonymous=
qits.containers.managed=volume
`)
	if !detail.CreatedAt.Equal(mustTime(t, "2026-08-11T15:03:01Z")) {
		t.Errorf("createdAt: got %v", detail.CreatedAt)
	}
	if got := detail.Labels["qits.containers.managed"]; got != "volume" {
		t.Errorf("managed label: got %q", got)
	}
	if got, ok := detail.Labels["com.docker.volume.anonymous"]; !ok || got != "" {
		t.Errorf("anonymous label: got %q present=%v", got, ok)
	}
}

// Java: DockerGcReadsTest.anUnlabelledVolumeIsOneLineAndNoLabels
func TestGcAnUnlabelledVolumeIsOneLineAndNoLabels(t *testing.T) {
	detail := ReadVolumeDetail("qits_shared_m2", "2026-08-08T09:57:31+02:00")
	if !detail.CreatedAt.Equal(mustTime(t, "2026-08-08T07:57:31Z")) {
		t.Errorf("createdAt: got %v", detail.CreatedAt)
	}
	if len(detail.Labels) != 0 {
		t.Errorf("labels: got %v", detail.Labels)
	}
}

// Java: DockerGcReadsTest.readsWhatAPruneReclaimedInBothSpellingsDockerHasUsed
func TestGcReadsWhatAPruneReclaimedInBothSpellings(t *testing.T) {
	// Docker 29's buildx prune, measured.
	eqInt64(t, "29 zero", 0, ReclaimedBytes("Total:\t0B"))
	eqInt64(t, "29", 1_093_000_000, ReclaimedBytes("Total:\t1.093GB"))
	// Docker 28 and earlier.
	eqInt64(t, "28", 1_200_000_000, ReclaimedBytes("Total reclaimed space: 1.2GB"))
}

// Java: DockerGcReadsTest.readsWhatADuSaysIsReclaimable
func TestGcReadsWhatADuSaysIsReclaimable(t *testing.T) {
	du := "tkbcthf8vndr0zh744zfh331p    true          2.981GB*   12 days ago\n" +
		"Shared:\t199GB\n" +
		"Private:\t103.5GB\n" +
		"Reclaimable:\t302.5GB\n" +
		"Total:\t302.5GB\n"
	eqInt64(t, "reclaimable", 302_500_000_000, ReclaimableBytes(du))
	want := "Shared: 199GB; Private: 103.5GB; Reclaimable: 302.5GB; Total: 302.5GB"
	if got := CacheSummary(du); got != want {
		t.Errorf("the per-record lines are dropped: want %q, got %q", want, got)
	}
}

// Java: DockerGcReadsTest.aDuWithNoReclaimableLineFallsBackToItsTotal
func TestGcADuWithNoReclaimableLineFallsBackToItsTotal(t *testing.T) {
	eqInt64(t, "total", 27_110_000_000, ReclaimableBytes("Total:\t27.11GB"))
}

// What the docker 29.10.1 CLI printed for systemDfVolumes, against a stand-in
// daemon answering both the API 1.44 and the API 1.52 shape (qits-3677).
const volumeUsageSample = `qits-mirror-state|1|1.235GB
big|0|3.457TB
unknown|-1|-1B
nousage|N/A|N/A
empty|2|0B
`

// Java: DockerGcReadsTest.readsEveryVolumeWithItsSizeAndLinksInDockersOrder
func TestGcReadsEveryVolumeWithItsSizeAndLinksInDockersOrder(t *testing.T) {
	want := []VolumeUsage{
		{"qits-mirror-state", 1_235_000_000, 1},
		{"big", 3_457_000_000_000, 0},
		{"unknown", VolumeUsageUnknown, VolumeUsageUnknown},
		{"nousage", VolumeUsageUnknown, VolumeUsageUnknown},
		{"empty", 0, 2},
	}
	if got := ReadVolumeUsage(volumeUsageSample); !reflect.DeepEqual(want, got) {
		t.Errorf("want %+v, got %+v", want, got)
	}
}

// Java: DockerGcReadsTest.anUnmeasuredSizeIsUnknownNeverZero
func TestGcAnUnmeasuredSizeIsUnknownNeverZero(t *testing.T) {
	for _, value := range []string{"N/A", "-1B", "<no value>", ""} {
		eqInt64(t, value, VolumeUsageUnknown, measuredBytes(value))
	}
	eqInt64(t, "0B", 0, measuredBytes("0B"))
	eqInt64(t, "262.1kB", 262_100, measuredBytes("262.1kB"))
	eqInt64(t, "1.2PB", 1_200_000_000_000_000, measuredBytes("1.2PB"))
}

// Java: DockerGcReadsTest.anEmptyAnswerIsNoVolumes
func TestGcAnEmptyAnswerIsNoVolumes(t *testing.T) {
	for _, output := range []string{"", "\n\n"} {
		if got := ReadVolumeUsage(output); got == nil || len(got) != 0 {
			t.Errorf("%q: want an empty, non-nil list, got %#v", output, got)
		}
	}
}

// Java: DockerGcReadsTest.aLineDockerDidNotPrintForAVolumeIsSkipped
func TestGcALineDockerDidNotPrintForAVolumeIsSkipped(t *testing.T) {
	got := ReadVolumeUsage(`WARNING: something docker said
|1|1kB
only|two
kept|3|1kB
kept|9|9GB
`)
	want := []VolumeUsage{{"kept", 1_000, 3}}
	if !reflect.DeepEqual(want, got) {
		t.Errorf("want %+v, got %+v", want, got)
	}
}

// Java: DockerGcReadsTest.theDriverReadsAnAnswerAnEmbedderRanItself — in Go
// DockerContainersDriver.readVolumeUsage and DockerGcReads.volumeUsage are one
// function, ReadVolumeUsage, so the claim is that it is exported and stable:
// two reads of one answer agree.
func TestGcTheDriverReadsAnAnswerAnEmbedderRanItself(t *testing.T) {
	if !reflect.DeepEqual(ReadVolumeUsage(volumeUsageSample), ReadVolumeUsage(volumeUsageSample)) {
		t.Error("two reads of one answer differ")
	}
}

// Go-only: lines split as Java's String.lines does, at \n, \r\n and \r.
func TestGcLinesOfSplitsLikeJava(t *testing.T) {
	want := []string{"a", "b", "c", "d"}
	if got := LinesOf("a\r\nb\rc\n  \n d \n"); !reflect.DeepEqual(want, got) {
		t.Errorf("want %q, got %q", want, got)
	}
}
