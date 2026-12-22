package docker

import (
	"slices"
	"strconv"
	"strings"
)

// The belts of the host-shaped values an embedder hands the host-run and
// bootstrap builders: host paths, one-word flag values, mount strings.
// Java: HostArgvBelts (package-private there, unexported here).

const (
	hostPathMax = 4096 // Java: HostArgvBelts.PATH_MAX
	wordMax     = 256  // Java: HostArgvBelts.WORD_MAX
)

var (
	memoryRe     = whole(`[0-9]+[bkmgBKMG]?`)
	digitsRe     = whole(`[0-9]+`)
	cpusetRe     = whole(`[0-9][0-9,-]*`)
	capabilityRe = whole(`[A-Z][A-Z_]*`)
	// qits-3206: /dev/<name>, optionally :<absolute container path>, optionally :<rwm>.
	deviceRe    = whole(`/dev/[A-Za-z0-9._/-]+(:/[A-Za-z0-9._/-]+)?(:[rwm]{1,3})?`)
	restartRe   = whole(`no|always|unless-stopped|on-failure(:[0-9]+)?`)
	publishRe   = whole(`[0-9A-Za-z\[][0-9A-Za-z.:\[\]/-]*`)
	userGroupRe = whole(`[a-z0-9_][a-z0-9_-]*(:[a-z0-9_][a-z0-9_-]*)?`)
	optionKeyRe = whole(`[a-zA-Z0-9][a-zA-Z0-9._-]*`)
	// Widened (qits-2302) so docker's SELinux relabel modes :Z and :z pass.
	mountModeRe    = whole(`[A-Za-z][A-Za-z,]*`)
	hostLabelKeyRe = whole(`[a-zA-Z0-9][a-zA-Z0-9._/-]*`)
)

// requireHostPath: a path the docker CLI reads on this host. A ':' is only
// allowed in an absolute or ./-relative path, so it cannot read as a ref.
func requireHostPath(what, path string) (string, error) {
	if isBlank(path) || javaLen(path) > hostPathMax || strings.HasPrefix(path, "-") ||
		anyRune(path, isISOControl) ||
		(strings.Contains(path, ":") && !strings.HasPrefix(path, "/") && !strings.HasPrefix(path, ".")) {
		return "", refuse(what, path)
	}
	return path, nil
}

func requireAbsolutePath(what, path string) (string, error) {
	if !strings.HasPrefix(path, "/") || javaLen(path) > hostPathMax || anyRune(path, isISOControl) {
		return "", refuse(what, path)
	}
	return path, nil
}

// requireWord: one element that cannot open with '-', no whitespace.
func requireWord(what, value string) (string, error) {
	if value == "" || javaLen(value) > wordMax || strings.HasPrefix(value, "-") ||
		anyRune(value, isJavaWhitespace) || anyRune(value, isISOControl) {
		return "", refuse(what, value)
	}
	return value, nil
}

// requireValue: requireWord that allows inner spaces.
func requireValue(what, value string) (string, error) {
	if value == "" || javaLen(value) > wordMax || strings.HasPrefix(value, "-") ||
		anyRune(value, isISOControl) {
		return "", refuse(what, value)
	}
	return value, nil
}

func requireOptionKey(what, key string) (string, error) { return matching(what, key, optionKeyRe) }

// requireNoControl: any value with no control character in it.
func requireNoControl(what, value string) (string, error) {
	if anyRune(value, isISOControl) {
		return "", refuse(what, value)
	}
	return value, nil
}

// requireMount: <volume or /abs>:<container path>[:<mode>].
func requireMount(mount string) (string, error) {
	parts := strings.Split(mount, ":")
	if len(parts) < 2 || len(parts) > 3 || anyRune(mount, isISOControl) {
		return "", refuse("mount", mount)
	}
	source := parts[0]
	if strings.HasPrefix(source, "/") {
		if _, err := requireAbsolutePath("mount", source); err != nil {
			return "", err
		}
	} else if _, err := RequireVolumeName(source); err != nil {
		return "", refuse("mount", mount)
	}
	if _, err := RequireContainerPath(parts[1]); err != nil {
		return "", refuse("mount", mount)
	}
	if len(parts) == 3 && !mountModeRe.MatchString(parts[2]) {
		return "", refuse("mount", mount)
	}
	return mount, nil
}

// requireMountSpec: a --mount long form, verbatim; docker parses its fields.
func requireMountSpec(spec string) (string, error) {
	if isBlank(spec) || javaLen(spec) > hostPathMax*2 || strings.HasPrefix(spec, "-") ||
		anyRune(spec, isISOControl) {
		return "", refuse("mount spec", spec)
	}
	return spec, nil
}

// requireLabelKey: docker's own label key shape, '/' included.
func requireLabelKey(key string) (string, error) {
	if key == "" || javaLen(key) > wordMax || !hostLabelKeyRe.MatchString(key) {
		return "", refuse("label key", key)
	}
	return key, nil
}

func requireMemory(memory string) (string, error)  { return matching("memory", memory, memoryRe) }
func requireCPUQuota(quota string) (string, error) { return matching("cpu quota", quota, digitsRe) }
func requireCpuset(cpus string) (string, error)    { return matching("cpuset", cpus, cpusetRe) }
func requireCapability(c string) (string, error)   { return matching("capability", c, capabilityRe) }

// requireCapabilityAdd refuses ALL: adding every capability is --privileged by another name.
func requireCapabilityAdd(capability string) (string, error) {
	if capability == "ALL" {
		return "", refuse("capability", capability)
	}
	return matching("capability", capability, capabilityRe)
}

// requireDevice: /dev/<x>[:/<path>][:<rwm>], no ".." segment, no repeated mode letter.
func requireDevice(device string) (string, error) {
	if _, err := matching("device", device, deviceRe); err != nil {
		return "", err
	}
	parts := strings.Split(device, ":")
	for _, part := range parts {
		if strings.HasPrefix(part, "/") && slices.Contains(strings.Split(part, "/"), "..") {
			return "", refuse("device", device)
		}
	}
	mode := ""
	if len(parts) > 1 && !strings.HasPrefix(parts[len(parts)-1], "/") {
		mode = parts[len(parts)-1]
	}
	seen := map[rune]bool{}
	for _, r := range mode {
		if seen[r] {
			return "", refuse("device", device)
		}
		seen[r] = true
	}
	return device, nil
}

func requireRestart(policy string) (string, error) {
	return matching("restart policy", policy, restartRe)
}
func requirePublish(publish string) (string, error) { return matching("publish", publish, publishRe) }
func requireUserAndGroup(user string) (string, error) {
	return matching("user", user, userGroupRe)
}

// requireOomScoreAdj: an int in -1000..1000, as Integer.parseInt reads one.
func requireOomScoreAdj(score string) (string, error) {
	if v, err := strconv.ParseInt(score, 10, 32); err == nil && v >= -1000 && v <= 1000 {
		return score, nil
	}
	return "", refuse("oom score adj", score)
}

func matching(what, value string, re interface{ MatchString(string) bool }) (string, error) {
	if javaLen(value) > wordMax || !re.MatchString(value) {
		return "", refuse(what, value)
	}
	return value, nil
}
