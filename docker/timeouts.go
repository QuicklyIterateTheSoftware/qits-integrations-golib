package docker

import "time"

// Every deadline and every output bound a docker call is given, in one place.
//
// Both are security properties rather than tuning: a docker call with no
// deadline is a worker held forever by a daemon that stopped answering, and a
// capture with no bound is a heap whose size the container chose. They are
// constants and not settings on purpose: a deployment that could set the run
// timeout to zero or lift the log bound could switch a guard off. If one has
// to move, it moves as a change here with a reason beside it.
//
// Java: ContainersTimeouts (qits-containers-javalib).
const (
	// TimeoutRun is a docker run. Generous, because it covers docker's
	// implicit pull of an image the host does not have.
	TimeoutRun = 3 * time.Minute // Java: ContainersTimeouts.RUN

	// TimeoutStart is a docker start of a container that is already there:
	// no image is fetched, but a loaded daemon takes a while to create the task.
	TimeoutStart = 60 * time.Second // Java: ContainersTimeouts.START

	// TimeoutInspect is an inspect: it reads local state, so a daemon that
	// cannot answer it is not answering.
	TimeoutInspect = 10 * time.Second // Java: ContainersTimeouts.INSPECT

	// TimeoutStop outlasts docker's own 10 s stop grace, and then some.
	TimeoutStop = 45 * time.Second // Java: ContainersTimeouts.STOP

	// TimeoutRemove is a forced remove, which does not wait on a graceful stop.
	TimeoutRemove = 30 * time.Second // Java: ContainersTimeouts.REMOVE

	// TimeoutLogs bounds a log tail in time as well as in bytes: a daemon can
	// stall mid-stream.
	TimeoutLogs = 20 * time.Second // Java: ContainersTimeouts.LOGS

	// TimeoutPull is an explicit pull, the one call that legitimately takes minutes.
	TimeoutPull = 10 * time.Minute // Java: ContainersTimeouts.PULL

	// TimeoutVolume is a volume create, remove or list: local metadata.
	TimeoutVolume = 20 * time.Second // Java: ContainersTimeouts.VOLUME

	// TimeoutDiskUsage is a docker system df, which walks every store.
	TimeoutDiskUsage = 60 * time.Second // Java: ContainersTimeouts.DISK_USAGE

	// TimeoutVolumeUsage is a docker system df -v (qits-3677): every volume
	// measured one by one, so twice TimeoutDiskUsage.
	TimeoutVolumeUsage = 120 * time.Second // Java: ContainersTimeouts.VOLUME_USAGE

	// TimeoutGcList is an image or container listing for a collection.
	TimeoutGcList = 60 * time.Second // Java: ContainersTimeouts.GC_LIST

	// TimeoutImageRemove is one docker image rm: removing a large image
	// unlinks every layer nothing else holds.
	TimeoutImageRemove = 2 * time.Minute // Java: ContainersTimeouts.IMAGE_REMOVE

	// TimeoutPrune is a build-cache prune, the one deadline in tens of
	// minutes: a deadline that cut it short would leave the daemon working
	// while the caller reported a failure it invented.
	TimeoutPrune = 30 * time.Minute // Java: ContainersTimeouts.PRUNE
)

const (
	// ListingMaxChars is how much of any listing is kept. Large, because a
	// build host carries thousands of objects, and a listing bounded away is
	// refused rather than read short: the tail bound drops the FRONT, which
	// for a listing is silent data loss (qits-3713).
	ListingMaxChars = 512_000 // Java: ContainersTimeouts.LISTING_MAX_CHARS

	// PruneMaxChars is how much of a prune's or a du's output is kept; their
	// summary is the last thing on the stream, which the tail bound keeps.
	PruneMaxChars = 64_000 // Java: ContainersTimeouts.PRUNE_MAX_CHARS

	// LogsMaxChars is how much of a container's output a caller may receive.
	LogsMaxChars = 64_000 // Java: ContainersTimeouts.LOGS_MAX_CHARS

	// LogsDefaultLines is how many lines a caller gets when it asks for no
	// particular number.
	LogsDefaultLines = 200 // Java: ContainersTimeouts.LOGS_DEFAULT_LINES

	// PullMaxChars is how much of a pull's progress is captured: enough to
	// name a failure, never a stream.
	PullMaxChars = 8_000 // Java: ContainersTimeouts.PULL_MAX_CHARS

	// RunMaxChars is how much of a docker run's output is kept: the refusal
	// is the whole diagnosis of a workload that never started.
	RunMaxChars = 64_000 // Java: ContainersTimeouts.RUN_MAX_CHARS

	// ShortMaxChars is every other call (inspect, stop, remove, a volume
	// operation): one short line. Never a listing; listings use ListingMaxChars.
	ShortMaxChars = 8_000 // Java: ContainersTimeouts.SHORT_MAX_CHARS
)
