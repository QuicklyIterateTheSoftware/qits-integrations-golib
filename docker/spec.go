package docker

import (
	_ "embed"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ContainerSpec is everything a launched container is: image, command,
// network, mounts and sandbox. Nothing here can express a privilege the
// renderer would not render: the one bind it knows is the docker socket, and
// it is a boolean, never a path. Java: spec.ContainerSpec (a frozen record;
// the fields keep its components' order, ContainerSpecShapeTest).
//
// Java validated in the record's constructor; Go validates in Validate, and
// every renderer calls it. Where Java had null, Go has the zero value: an
// empty User, ExplicitName or SecurityPosture string field is "unset".
type ContainerSpec struct {
	Image      string
	Entrypoint []string // the first word is --entrypoint, the rest lead the args
	Args       []string
	Env        map[string]string // rendered sorted by key
	// ExtraLabels are the owner's own labels, never inside the namespace.
	ExtraLabels      map[string]string
	Network          string // "" is "bridge", the Java builder's default
	Aliases          []string
	AddHosts         []string
	VolumeMounts     []VolumeMount
	SharedMounts     []SharedMount
	HostDockerSocket bool
	Security         SecurityPosture
	PullPolicy       PullPolicy
	ExplicitName     string
	User             string
	Init             bool
	DNS              []string
	ExtraNetworks    []string
	Devices          []string // qits-4169: --device <host path>, right after --user
	GroupAdd         []string // qits-4169: --group-add, right after the devices
	// ShmSize is how much /dev/shm may hold (qits-5317: --shm-size, right after
	// the groups). It takes only what is used, which counts towards the memory
	// limit. "" leaves docker's default, 64 MB.
	ShmSize string
	// Tmpfs are further directories in memory (qits-5474: --tmpfs, right after
	// the shared memory).
	Tmpfs []Tmpfs
}

// Tmpfs is a directory of a container that is in memory, which every user of
// it may write to and run programs from. Like ShmSize, Size is a bound: what
// is used counts towards the memory limit.
type Tmpfs struct{ ContainerPath, Size string }

// VolumeMount is a named volume at a container path. Java: ContainerSpec.VolumeMount.
type VolumeMount struct{ VolumeName, ContainerPath string }

// SharedMount is a shared volume at a container path. Java: ContainerSpec.SharedMount.
type SharedMount struct{ SharedName, ContainerPath string }

// SecurityPosture is the sandbox. Each flag renders only when set, so unset
// stays a different statement from off. Java: ContainerSpec.SecurityPosture
// (null is "" or a nil pointer here).
type SecurityPosture struct {
	CapDropAll      bool
	NoNewPrivileges bool
	Memory          string
	MemorySwap      string
	PidsLimit       *int64
	Cpus            string
	OomScoreAdj     *int
}

// PullPolicy says when the image is pulled. "" is PullMissing.
// Java: ContainerSpec.PullPolicy.
type PullPolicy string

const (
	PullMissing PullPolicy = "MISSING"
	PullAlways  PullPolicy = "ALWAYS"
	PullNever   PullPolicy = "NEVER"
)

// EffectivePullPolicy is the policy with "" read as PullMissing.
func (s ContainerSpec) EffectivePullPolicy() PullPolicy {
	if s.PullPolicy == "" {
		return PullMissing
	}
	return s.PullPolicy
}

// NetworkName is the primary network, "" read as "bridge".
func (s ContainerSpec) NetworkName() string {
	if s.Network == "" {
		return "bridge"
	}
	return s.Network
}

// Validate runs the record constructor's belts. Java: the ContainerSpec,
// VolumeMount and SharedMount canonical constructors.
func (s ContainerSpec) Validate() error {
	if _, err := RequireImage(s.Image); err != nil {
		return err
	}
	network := s.NetworkName()
	if _, err := RequireNetwork(network); err != nil {
		return err
	}
	for k := range s.Env {
		if _, err := RequireEnvKey(k); err != nil {
			return err
		}
	}
	if _, err := RequireExtraLabels(s.ExtraLabels); err != nil {
		return err
	}
	if err := each(s.Aliases, RequireAlias); err != nil {
		return err
	}
	if err := each(s.AddHosts, RequireAddHost); err != nil {
		return err
	}
	for _, m := range s.VolumeMounts {
		if _, err := RequireVolumeName(m.VolumeName); err != nil {
			return err
		}
		if _, err := RequireContainerPath(m.ContainerPath); err != nil {
			return err
		}
	}
	for _, m := range s.SharedMounts {
		if _, err := RequireVolumeName(m.SharedName); err != nil {
			return err
		}
		if _, err := RequireContainerPath(m.ContainerPath); err != nil {
			return err
		}
	}
	switch s.PullPolicy {
	case "", PullMissing, PullAlways, PullNever:
	default:
		return refusal("Invalid pull policy: " + Safely(string(s.PullPolicy)))
	}
	if !isBlank(s.ExplicitName) {
		if _, err := RequireContainerName(s.ExplicitName); err != nil {
			return err
		}
	}
	if !isBlank(s.User) {
		if _, err := RequireUser(s.User); err != nil {
			return err
		}
	}
	if err := each(s.DNS, RequireDNSServer); err != nil {
		return err
	}
	if err := each(s.ExtraNetworks, RequireNetwork); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, extra := range s.ExtraNetworks {
		if extra == network || seen[extra] {
			return refusal("Invalid extra network: '" + extra +
				"' repeats the primary network or another extra network")
		}
		seen[extra] = true
	}
	if err := each(s.Devices, RequireDevicePath); err != nil {
		return err
	}
	if err := each(s.GroupAdd, RequireGroup); err != nil {
		return err
	}
	if s.ShmSize != "" {
		if _, err := matching("shm size", s.ShmSize, memoryRe); err != nil {
			return err
		}
	}
	for _, t := range s.Tmpfs {
		if _, err := RequireContainerPath(t.ContainerPath); err != nil {
			return err
		}
		if _, err := matching("tmpfs size", t.Size, memoryRe); err != nil {
			return err
		}
	}
	return nil
}

// user is the spec's user, blank read as unset (Java normalised it so).
func (s ContainerSpec) user() string {
	if isBlank(s.User) {
		return ""
	}
	return s.User
}

func each(values []string, belt func(string) (string, error)) error {
	for _, v := range values {
		if _, err := belt(v); err != nil {
			return err
		}
	}
	return nil
}

// VolumeSpec is a volume to create: its name and the owner's extra labels.
// Java: spec.VolumeSpec.
type VolumeSpec struct {
	Name        string
	ExtraLabels map[string]string
	// Directory is the directory of the host that the volume is, "" for one of docker's own. It has to
	// exist when a container mounts the volume. Only one below /srv is taken: a volume of any other would open
	// the host to whoever mounts it. Removing the volume leaves the directory and its files.
	// Files can be hard-linked between it and whatever else a container sees through a mount above it (qits-5400).
	Directory string
}

var volumeDirectory = regexp.MustCompile(`^/srv(/[A-Za-z0-9][A-Za-z0-9._-]*)+$`)

// Validate is the record constructor's belts. Java: VolumeSpec's constructor.
func (v VolumeSpec) Validate() error {
	if _, err := RequireVolumeName(v.Name); err != nil {
		return err
	}
	if v.Directory != "" && !volumeDirectory.MatchString(v.Directory) {
		return refuse("volume directory, it must be below /srv", v.Directory)
	}
	_, err := RequireExtraLabels(v.ExtraLabels)
	return err
}

// VolumeView mounts a volume read-only, by one directory, or both
// (qits-3545): one --mount after the spec's -v mounts. Java: spec.VolumeView.
type VolumeView struct {
	VolumeName    string
	Subpath       string // "" is the whole volume
	ContainerPath string
	ReadOnly      bool
}

// VolumeViewReadOnly is a read-only view of a whole volume, or of subpath
// when one is given. Java: VolumeView.readOnly (both overloads).
func VolumeViewReadOnly(volumeName, subpath, containerPath string) VolumeView {
	return VolumeView{VolumeName: volumeName, Subpath: subpath, ContainerPath: containerPath, ReadOnly: true}
}

// Validate is the record constructor's belts. Java: VolumeView's constructor.
func (v VolumeView) Validate() error {
	if _, err := RequireVolumeName(v.VolumeName); err != nil {
		return err
	}
	if v.Subpath != "" {
		if _, err := RequireVolumeSubpath(v.Subpath); err != nil {
			return err
		}
	}
	_, err := RequireMountTarget(v.ContainerPath)
	return err
}

// Spelling is the --mount value: type=volume,source=,target=[,readonly][,volume-subpath=].
// Java: VolumeView.spelling.
func (v VolumeView) Spelling() string {
	s := "type=volume,source=" + v.VolumeName + ",target=" + v.ContainerPath
	if v.ReadOnly {
		s += ",readonly"
	}
	if v.Subpath != "" {
		s += ",volume-subpath=" + v.Subpath
	}
	return s
}

// LifecycleType is how long a container is meant to live. Java: LifecyclePolicy.Type.
type LifecycleType int

const (
	LifecycleEphemeral LifecycleType = iota + 1 // Java: EPHEMERAL
	LifecycleIdleStop                           // Java: IDLE_STOP
	LifecycleExplicit                           // Java: EXPLICIT
)

func (t LifecycleType) String() string {
	switch t {
	case LifecycleEphemeral:
		return "EPHEMERAL"
	case LifecycleIdleStop:
		return "IDLE_STOP"
	case LifecycleExplicit:
		return "EXPLICIT"
	}
	return fmt.Sprintf("LifecycleType(%d)", int(t))
}

// LifecyclePolicy decides the restart policy a container renders with: an
// ephemeral one renders none (a workload that died is a diagnosis, not
// something to restart), the long-lived ones render --restart unless-stopped.
// Java: spec.LifecyclePolicy (a zero Duration is Java's null).
type LifecyclePolicy struct {
	Type      LifecycleType
	IdleAfter time.Duration
	MaxAge    time.Duration
}

// Ephemeral, IdleStop and ExplicitLifetime are the three policies.
// Java: LifecyclePolicy.ephemeral, idleStop, explicitLifetime.
func Ephemeral(maxAge time.Duration) LifecyclePolicy {
	return LifecyclePolicy{Type: LifecycleEphemeral, MaxAge: maxAge}
}
func IdleStop(idleAfter time.Duration) LifecyclePolicy {
	return LifecyclePolicy{Type: LifecycleIdleStop, IdleAfter: idleAfter}
}
func ExplicitLifetime() LifecyclePolicy { return LifecyclePolicy{Type: LifecycleExplicit} }

// RestartsUnlessStopped: every type but EPHEMERAL. Java: restartsUnlessStopped.
func (p LifecyclePolicy) RestartsUnlessStopped() bool { return p.Type != LifecycleEphemeral }

// Recreatable: every type but EPHEMERAL. Java: recreatable.
func (p LifecyclePolicy) Recreatable() bool { return p.Type != LifecycleEphemeral }

// Validate refuses a policy with no type. Java: the record constructor.
func (p LifecyclePolicy) Validate() error {
	if p.Type < LifecycleEphemeral || p.Type > LifecycleExplicit {
		return refusal("Invalid lifecycle policy: no type")
	}
	return nil
}

// UserNamespaces is leave for a container to make user namespaces of its own,
// what rootless BuildKit needs to build an image inside it (qits-3959). It is
// passed beside the spec to Create, never part of it. It renders --user
// <uid>:<gid> and, right after --cap-drop=ALL, --cap-add=SETGID
// --cap-add=SETUID --security-opt=seccomp=<SeccompProfilePath>
// [--security-opt=apparmor=<AppArmorProfile>]. The spec must drop every
// capability, run as a numeric uid that is not 0, bind no docker socket and
// not set no-new-privileges, or Create refuses it. Java: spec.UserNamespaces.
type UserNamespaces struct {
	// SeccompProfilePath is the absolute path of a file holding SeccompProfile,
	// which the caller writes where its docker CLI reads it.
	SeccompProfilePath string
	// AppArmorProfile is a loaded profile's name, or "" on a host without AppArmor.
	AppArmorProfile string
	// GID is the container's primary group, not 0.
	GID int
}

var (
	seccompPathRe = whole(`/[A-Za-z0-9._/-]+`)
	appArmorRe    = whole(`[A-Za-z0-9][A-Za-z0-9._-]{0,63}`)
)

// Validate is the record constructor's belts. Java: UserNamespaces' constructor.
func (u UserNamespaces) Validate() error {
	p := u.SeccompProfilePath
	if !seccompPathRe.MatchString(p) || strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") {
		return refusal("Invalid seccomp profile path: '" + p + "'")
	}
	if u.AppArmorProfile != "" && !appArmorRe.MatchString(u.AppArmorProfile) {
		return refusal("Invalid AppArmor profile: '" + u.AppArmorProfile + "'")
	}
	if u.GID <= 0 {
		return refusal(fmt.Sprintf("Invalid gid: %d", u.GID))
	}
	return nil
}

// SeccompAdded are the calls the profile allows outright beyond docker's
// default (moby/profiles 9ee3204f). Java: UserNamespaces.SECCOMP_ADDED.
var SeccompAdded = []string{"mount", "umount2", "pivot_root", "sethostname"}

// SeccompProfile is the seccomp profile a UserNamespaces container runs
// under: docker's default (moby/profiles seccomp/default.json at 9ee3204f,
// 2026-11-10) with five rules appended — clone, unshare and setns with any
// namespace flag but CLONE_NEWPID and CLONE_NEWNET; SeccompAdded; and keyctl,
// add_key and request_key answered ENOSYS. Byte for byte the Java constant
// (seccomp-userns.json is extracted from it; seccomp_test.go pins its hash).
// Java: UserNamespaces.SECCOMP_PROFILE.
//
//go:embed seccomp-userns.json
var SeccompProfile string

// sortedKeys answers a map's keys in byte order; Java's TreeMap ordered by
// UTF-16 code unit, the same order for every ASCII key.
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
