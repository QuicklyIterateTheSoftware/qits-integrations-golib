package docker

import (
	"strconv"
	"strings"
)

// Exec is exec <reference> <command...> with no -i or -t: the system
// runner's DOCKER exec relay (qits targets docker exec), whose command is
// its caller's (owner rule 2026-11-13, qits-2289). No element may carry a
// NUL, and the program cannot be option-shaped or carry a control
// character. Java: docker.ExecArgv.exec.
func (a Argv) Exec(reference string, command []string) ([]string, error) {
	if len(command) == 0 {
		return nil, refusal("Invalid exec: no command")
	}
	if _, err := RequireReference(reference); err != nil {
		return nil, err
	}
	argv := a.with("exec", reference)
	for _, element := range command {
		if strings.ContainsRune(element, 0) {
			return nil, refuse("exec argument", element)
		}
		argv = append(argv, element)
	}
	program := command[0]
	if program == "" || strings.HasPrefix(program, "-") || anyRune(program, isISOControl) {
		return nil, refuse("exec command", program)
	}
	return argv, nil
}

// HostRunMode is how a host run starts. Java: HostRunSpec.Mode.
type HostRunMode int

const (
	HostRunDetached HostRunMode = iota + 1 // run -d, named
	HostRunRemove                          // run --rm
	HostRunCreate                          // create
)

// HostRunKind is one option of a host run. Java: HostRunSpec.Kind.
type HostRunKind int

const (
	OptInteractive HostRunKind = iota + 1
	OptInteractiveTTY
	OptPrivileged
	OptPidHost
	OptNetwork
	OptDNS
	OptLabel
	OptRestart
	OptCapDrop
	OptCapAdd
	OptDevice
	OptSecurityOpt
	OptPublish
	OptMemory
	OptCPUQuota
	OptCpusetCpus
	OptOomScoreAdj
	OptVolume
	OptMount
	OptEnv
	OptEnvName
	OptEnvFile
	OptUser
	OptGroupAdd
	OptWorkdir
	OptEntrypoint
)

// HostRunOption is one option, in the caller's order. Java: HostRunSpec.Option.
type HostRunOption struct {
	Kind  HostRunKind
	Key   string
	Value string
}

// HostRunSpec is an embedder's own one-shot helper or long-lived host
// container (qits-2212): the options keep the caller's order, and each value
// is belted when rendered. --rm lives here and nowhere else in the package.
// Java: spec.HostRunSpec.
type HostRunSpec struct {
	Mode    HostRunMode
	Name    string // "" is none; a detached run must name one
	Options []HostRunOption
	Image   string
	Args    []string
}

// HostRunBuilder builds a HostRunSpec in call order. Java: HostRunSpec.Builder.
type HostRunBuilder struct{ spec HostRunSpec }

// HostRunDetachedSpec is a named run -d. Java: HostRunSpec.detached.
func HostRunDetachedSpec(name, image string) *HostRunBuilder {
	return &HostRunBuilder{spec: HostRunSpec{Mode: HostRunDetached, Name: name, Image: image}}
}

// HostRunRemovedSpec is a run --rm. Java: HostRunSpec.removed.
func HostRunRemovedSpec(image string) *HostRunBuilder {
	return &HostRunBuilder{spec: HostRunSpec{Mode: HostRunRemove, Image: image}}
}

// HostRunCreatedSpec is a create. Java: HostRunSpec.created.
func HostRunCreatedSpec(image string) *HostRunBuilder {
	return &HostRunBuilder{spec: HostRunSpec{Mode: HostRunCreate, Image: image}}
}

func (b *HostRunBuilder) add(kind HostRunKind, key, value string) *HostRunBuilder {
	b.spec.Options = append(b.spec.Options, HostRunOption{Kind: kind, Key: key, Value: value})
	return b
}

func (b *HostRunBuilder) Name(name string) *HostRunBuilder { b.spec.Name = name; return b }
func (b *HostRunBuilder) Interactive() *HostRunBuilder     { return b.add(OptInteractive, "", "") }
func (b *HostRunBuilder) InteractiveTTY() *HostRunBuilder  { return b.add(OptInteractiveTTY, "", "") }
func (b *HostRunBuilder) Privileged() *HostRunBuilder      { return b.add(OptPrivileged, "", "") }
func (b *HostRunBuilder) PidHost() *HostRunBuilder         { return b.add(OptPidHost, "", "") }
func (b *HostRunBuilder) Network(n string) *HostRunBuilder { return b.add(OptNetwork, "", n) }
func (b *HostRunBuilder) DNS(server string) *HostRunBuilder {
	return b.add(OptDNS, "", server)
}
func (b *HostRunBuilder) Label(key, value string) *HostRunBuilder {
	return b.add(OptLabel, key, value)
}
func (b *HostRunBuilder) Restart(policy string) *HostRunBuilder { return b.add(OptRestart, "", policy) }
func (b *HostRunBuilder) CapDrop(c string) *HostRunBuilder      { return b.add(OptCapDrop, "", c) }
func (b *HostRunBuilder) CapAdd(c string) *HostRunBuilder       { return b.add(OptCapAdd, "", c) }
func (b *HostRunBuilder) Device(d string) *HostRunBuilder       { return b.add(OptDevice, "", d) }
func (b *HostRunBuilder) SecurityOpt(o string) *HostRunBuilder  { return b.add(OptSecurityOpt, "", o) }
func (b *HostRunBuilder) Publish(p string) *HostRunBuilder      { return b.add(OptPublish, "", p) }
func (b *HostRunBuilder) Memory(m string) *HostRunBuilder       { return b.add(OptMemory, "", m) }
func (b *HostRunBuilder) CPUQuota(microseconds int64) *HostRunBuilder {
	return b.add(OptCPUQuota, "", strconv.FormatInt(microseconds, 10))
}
func (b *HostRunBuilder) CpusetCpus(cpus string) *HostRunBuilder {
	return b.add(OptCpusetCpus, "", cpus)
}
func (b *HostRunBuilder) OomScoreAdj(score int) *HostRunBuilder {
	return b.add(OptOomScoreAdj, "", strconv.Itoa(score))
}
func (b *HostRunBuilder) Volume(mount string) *HostRunBuilder { return b.add(OptVolume, "", mount) }
func (b *HostRunBuilder) Mount(spec string) *HostRunBuilder   { return b.add(OptMount, "", spec) }
func (b *HostRunBuilder) Env(key, value string) *HostRunBuilder {
	return b.add(OptEnv, key, value)
}

// EnvName passes a variable by name only (-e KEY): its value is this
// process's, never an argv element, which is how a secret is handed over.
func (b *HostRunBuilder) EnvName(key string) *HostRunBuilder  { return b.add(OptEnvName, "", key) }
func (b *HostRunBuilder) EnvFile(file string) *HostRunBuilder { return b.add(OptEnvFile, "", file) }
func (b *HostRunBuilder) User(user string) *HostRunBuilder    { return b.add(OptUser, "", user) }
func (b *HostRunBuilder) GroupAdd(g string) *HostRunBuilder   { return b.add(OptGroupAdd, "", g) }
func (b *HostRunBuilder) Workdir(path string) *HostRunBuilder { return b.add(OptWorkdir, "", path) }
func (b *HostRunBuilder) Entrypoint(program string) *HostRunBuilder {
	return b.add(OptEntrypoint, "", program)
}
func (b *HostRunBuilder) Args(args ...string) *HostRunBuilder {
	b.spec.Args = append(b.spec.Args, args...)
	return b
}

// Build answers a copy of the spec, so the builder can go on.
func (b *HostRunBuilder) Build() HostRunSpec {
	s := b.spec
	s.Options = append([]HostRunOption(nil), b.spec.Options...)
	s.Args = append([]string(nil), b.spec.Args...)
	return s
}

// HostRun renders a HostRunSpec: the mode's words, --name, every option in
// the caller's order with its flag spelling from qits-bootstrap-cli, the
// image, the arguments. Java: docker.HostRunArgv.render.
func (a Argv) HostRun(spec HostRunSpec) ([]string, error) {
	argv := a.with()
	switch spec.Mode {
	case HostRunDetached:
		if spec.Name == "" {
			return nil, refusal("Invalid host run: a detached container is named")
		}
		argv = append(argv, "run", "-d")
	case HostRunRemove:
		argv = append(argv, "run", "--rm")
	case HostRunCreate:
		argv = append(argv, "create")
	default:
		return nil, refusal("Invalid host run: no mode")
	}
	if spec.Name != "" {
		if _, err := RequireReference(spec.Name); err != nil {
			return nil, err
		}
		argv = append(argv, "--name", spec.Name)
	}
	for _, o := range spec.Options {
		var err error
		if argv, err = hostRunOption(argv, o); err != nil {
			return nil, err
		}
	}
	if _, err := RequireImage(spec.Image); err != nil {
		return nil, err
	}
	return append(append(argv, spec.Image), spec.Args...), nil
}

func hostRunOption(argv []string, o HostRunOption) ([]string, error) {
	pair := func(flag string, belt func(string) (string, error), value string) ([]string, error) {
		if _, err := belt(value); err != nil {
			return nil, err
		}
		return append(argv, flag, value), nil
	}
	v := o.Value
	switch o.Kind {
	case OptInteractive:
		return append(argv, "-i"), nil
	case OptInteractiveTTY:
		return append(argv, "-it"), nil
	case OptPrivileged:
		return append(argv, "--privileged"), nil
	case OptPidHost:
		return append(argv, "--pid=host"), nil
	case OptNetwork:
		return pair("--network", RequireNetwork, v)
	case OptDNS:
		return pair("--dns", RequireDNSServer, v)
	case OptLabel:
		if _, err := requireLabelKey(o.Key); err != nil {
			return nil, err
		}
		if _, err := requireNoControl("label value", v); err != nil {
			return nil, err
		}
		return append(argv, "--label", o.Key+"="+v), nil
	case OptRestart:
		return pair("--restart", requireRestart, v)
	case OptCapDrop:
		return pair("--cap-drop", requireCapability, v)
	case OptCapAdd:
		return pair("--cap-add", requireCapabilityAdd, v)
	case OptDevice:
		return pair("--device", requireDevice, v)
	case OptSecurityOpt:
		return pair("--security-opt", func(s string) (string, error) { return requireWord("security option", s) }, v)
	case OptPublish:
		return pair("-p", requirePublish, v)
	case OptMemory:
		return pair("--memory", requireMemory, v)
	case OptCPUQuota:
		return pair("--cpu-quota", requireCPUQuota, v)
	case OptCpusetCpus:
		return pair("--cpuset-cpus", requireCpuset, v)
	case OptOomScoreAdj:
		return pair("--oom-score-adj", requireOomScoreAdj, v)
	case OptVolume:
		return pair("-v", requireMount, v)
	case OptMount:
		return pair("--mount", requireMountSpec, v)
	case OptEnv:
		if _, err := RequireEnvKey(o.Key); err != nil {
			return nil, err
		}
		return append(argv, "-e", o.Key+"="+v), nil
	case OptEnvName:
		return pair("-e", RequireEnvKey, v)
	case OptEnvFile:
		return pair("--env-file", func(s string) (string, error) { return requireHostPath("env file", s) }, v)
	case OptUser:
		return pair("--user", requireUserAndGroup, v)
	case OptGroupAdd:
		return pair("--group-add", RequireGroup, v)
	case OptWorkdir:
		return pair("-w", func(s string) (string, error) { return requireAbsolutePath("working directory", s) }, v)
	case OptEntrypoint:
		return pair("--entrypoint", func(s string) (string, error) { return requireWord("entrypoint", s) }, v)
	}
	return nil, refusal("Invalid host run option: " + strconv.Itoa(int(o.Kind)))
}
