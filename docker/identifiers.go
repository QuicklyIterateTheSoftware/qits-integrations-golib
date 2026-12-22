package docker

import (
	"fmt"
	"regexp"
	"strings"
)

// The belts every untrusted string passes before it becomes an argv element.
// Java: ContainersIdentifiers. Each Require* returns the value unchanged or a
// *RefusedError with the Java message. An argv builder runs them again on
// every value it renders: the API layer is one checkpoint, this is the
// second, and neither has to be trusted alone.

// Lengths, as in Java (UTF-16 code units, see javaLen).
const (
	OwnerMax     = 64  // Java: ContainersIdentifiers.OWNER_MAX
	RefMax       = 190 // Java: ContainersIdentifiers.REF_MAX
	NameMax      = 190 // Java: ContainersIdentifiers.NAME_MAX
	ReferenceMax = 128 // Java: ContainersIdentifiers.REFERENCE_MAX
	AliasMax     = 63  // Java: ContainersIdentifiers.ALIAS_MAX
	// KeepStorageMax is a petabyte: the largest keep-storage a prune takes.
	KeepStorageMax int64 = 1_000_000_000_000_000 // Java: ContainersIdentifiers.KEEP_STORAGE_MAX
)

// BuilderPrefix is the name docker gives a buildx builder's container.
// Java: ContainersIdentifiers.BUILDER_PREFIX.
const BuilderPrefix = "buildx_buildkit_"

// PlatformBuilder is the platform's own buildkitd container.
// Java: ContainersIdentifiers.PLATFORM_BUILDER.
const PlatformBuilder = "qits-buildkitd"

func whole(re string) *regexp.Regexp { return regexp.MustCompile(`^(?:` + re + `)$`) }

const ipv4Octet = `(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])`

var (
	dnsLabelRe         = whole(`[a-z0-9][a-z0-9-]*`)
	envKeyRe           = whole(`[A-Za-z_][A-Za-z0-9_]*`)
	volumeNameRe       = whole(`[a-zA-Z0-9][a-zA-Z0-9_.-]*`)
	volumeSubpathRe    = whole(`[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*`)
	hostEntryRe        = whole(`[A-Za-z0-9][A-Za-z0-9._:-]*`)
	userNameRe         = whole(`[a-z0-9_][a-z0-9_-]*`)
	networkNameRe      = whole(`[a-zA-Z0-9][a-zA-Z0-9_.-]*`)
	imageIDRe          = whole(`(sha256:)?[0-9a-f]{12,64}`)
	builderContainerRe = whole(BuilderPrefix + `[a-zA-Z0-9][a-zA-Z0-9_.-]*`)
	referenceRe        = whole(`[A-Za-z0-9][A-Za-z0-9_.-]*`)
	fullIDRe           = whole(`[0-9a-f]{64}`)
	labelKeyRe         = whole(`[a-zA-Z0-9][a-zA-Z0-9._-]*`)
	ipv4LiteralRe      = whole(ipv4Octet + `(\.` + ipv4Octet + `){3}`)
	ipv6LiteralRe      = whole(`([0-9a-fA-F]{1,4}:){7}[0-9a-fA-F]{1,4}|` +
		`([0-9a-fA-F]{1,4}:){1,7}:|` +
		`([0-9a-fA-F]{1,4}:){1,6}:[0-9a-fA-F]{1,4}|` +
		`([0-9a-fA-F]{1,4}:){1,5}(:[0-9a-fA-F]{1,4}){1,2}|` +
		`([0-9a-fA-F]{1,4}:){1,4}(:[0-9a-fA-F]{1,4}){1,3}|` +
		`([0-9a-fA-F]{1,4}:){1,3}(:[0-9a-fA-F]{1,4}){1,4}|` +
		`([0-9a-fA-F]{1,4}:){1,2}(:[0-9a-fA-F]{1,4}){1,5}|` +
		`[0-9a-fA-F]{1,4}:((:[0-9a-fA-F]{1,4}){1,6})|` +
		`:((:[0-9a-fA-F]{1,4}){1,7}|:)|` +
		`::(ffff(:0{1,4})?:)?` + ipv4Octet + `(\.` + ipv4Octet + `){3}|` +
		`([0-9a-fA-F]{1,4}:){1,4}:` + ipv4Octet + `(\.` + ipv4Octet + `){3}`)
)

func requireDNSLabel(value string, max int, what string) (string, error) {
	if value == "" || javaLen(value) > max || !dnsLabelRe.MatchString(value) {
		return "", refuse(what, value)
	}
	return value, nil
}

// RequireOwner: a DNS label of at most 64. Java: ContainersIdentifiers.requireOwner.
func RequireOwner(owner string) (string, error) { return requireDNSLabel(owner, OwnerMax, "owner") }

// RequireWorkload: a DNS label of at most 64. Java: requireWorkload.
func RequireWorkload(workload string) (string, error) {
	return requireDNSLabel(workload, OwnerMax, "workload")
}

// RequireRef: a DNS label of at most 190, wide enough for a UUID. Java: requireRef.
func RequireRef(ref string) (string, error) { return requireDNSLabel(ref, RefMax, "ref") }

// RequireContainerName: a name this library's embedder gives a container, a
// DNS label. Java: requireContainerName.
func RequireContainerName(name string) (string, error) {
	return requireDNSLabel(name, NameMax, "container name")
}

// RequireReference: a container someone else named or docker printed (an id,
// a swarm task name). Java: requireReference(String).
func RequireReference(reference string) (string, error) {
	return RequireReferenceOf("container", reference)
}

// RequireReferenceOf is RequireReference with the field named in the
// refusal ("Invalid <what> reference"). Java: requireReference(String, String).
func RequireReferenceOf(what, reference string) (string, error) {
	if reference == "" || javaLen(reference) > ReferenceMax || !referenceRe.MatchString(reference) {
		return "", refuse(what+" reference", reference)
	}
	return reference, nil
}

// RequireFullID: a whole 64-hex container id. Java: requireFullId.
func RequireFullID(id string) (string, error) {
	if !fullIDRe.MatchString(id) {
		return "", refuse("container id", id)
	}
	return id, nil
}

// RequireAlias: a network alias, a DNS label of at most 63. Java: requireAlias.
func RequireAlias(alias string) (string, error) {
	return requireDNSLabel(alias, AliasMax, "network alias")
}

// RequireVolumeName: docker's volume charset. Java: requireVolumeName.
func RequireVolumeName(name string) (string, error) {
	if javaLen(name) > NameMax || !volumeNameRe.MatchString(name) {
		return "", refuse("volume name", name)
	}
	return name, nil
}

// RequireVolumeSubpath: a relative path inside a volume, no "." or ".."
// segment. Java: requireVolumeSubpath.
func RequireVolumeSubpath(subpath string) (string, error) {
	if javaLen(subpath) > NameMax*2 || !volumeSubpathRe.MatchString(subpath) {
		return "", refuse("volume subpath", subpath)
	}
	for _, s := range strings.Split(subpath, "/") {
		if s == "." || s == ".." {
			return "", refuse("volume subpath", subpath)
		}
	}
	return subpath, nil
}

// RequireMountTarget: a container path that cannot forge a --mount field.
// Java: requireMountTarget.
func RequireMountTarget(path string) (string, error) {
	if _, err := RequireContainerPath(path); err != nil {
		return "", err
	}
	if strings.ContainsAny(path, `,"`) {
		return "", refuse("container path", path)
	}
	return path, nil
}

// RequireUser: a user name or a numeric uid. Java: requireUser.
func RequireUser(user string) (string, error) {
	if user == "" || javaLen(user) > OwnerMax || !userNameRe.MatchString(user) {
		return "", refuse("user", user)
	}
	return user, nil
}

// RequireGroup: a group name or a numeric gid. Java: requireGroup.
func RequireGroup(group string) (string, error) {
	if group == "" || javaLen(group) > OwnerMax || !userNameRe.MatchString(group) {
		return "", refuse("group", group)
	}
	return group, nil
}

// RequireNetwork: docker's network charset. Java: requireNetwork.
func RequireNetwork(network string) (string, error) {
	if javaLen(network) > NameMax || !networkNameRe.MatchString(network) {
		return "", refuse("network", network)
	}
	return network, nil
}

// RequireImage: an image reference is loose, but never blank, never
// option-shaped, never whitespace or a control character. Java: requireImage.
func RequireImage(image string) (string, error) {
	if isBlank(image) || strings.HasPrefix(image, "-") ||
		anyRune(image, isJavaWhitespace) || anyRune(image, isISOControl) {
		return "", refuse("image", image)
	}
	return image, nil
}

// RequireEnvKey: a POSIX-shaped variable name. Java: requireEnvKey.
func RequireEnvKey(key string) (string, error) {
	if key == "" || javaLen(key) > NameMax || !envKeyRe.MatchString(key) {
		return "", refuse("environment key", key)
	}
	return key, nil
}

// RequireExtraLabelKey: a label key's charset; the namespace belt is
// LabelNamespace.RequireOwnerLabels. Java: requireExtraLabelKey.
func RequireExtraLabelKey(key string) (string, error) {
	if key == "" || javaLen(key) > NameMax || !labelKeyRe.MatchString(key) {
		return "", refuse("label key", key)
	}
	return key, nil
}

// RequireExtraLabels checks every key of a label map and answers a copy.
// Java: requireExtraLabels (it answered a sorted map; a Go map has no order,
// and every renderer sorts).
func RequireExtraLabels(labels map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(labels))
	for k, v := range labels {
		if _, err := RequireExtraLabelKey(k); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

// RequireContainerPath: absolute, no ':' (it would forge a -v field), no
// control character. Java: requireContainerPath.
func RequireContainerPath(path string) (string, error) {
	if !strings.HasPrefix(path, "/") || javaLen(path) > NameMax*2 ||
		strings.Contains(path, ":") || anyRune(path, isISOControl) {
		return "", refuse("container path", path)
	}
	return path, nil
}

// RequireDevicePath: a host device for --device, absolute, no ':', no
// whitespace or control character. Java: requireDevicePath.
func RequireDevicePath(path string) (string, error) {
	if !strings.HasPrefix(path, "/") || javaLen(path) > NameMax*2 || strings.Contains(path, ":") ||
		anyRune(path, func(r rune) bool { return isISOControl(r) || isJavaWhitespace(r) }) {
		return "", refuse("device path", path)
	}
	return path, nil
}

// RequireAddHost: name:target, both halves. Java: requireAddHost.
func RequireAddHost(entry string) (string, error) {
	split := strings.IndexByte(entry, ':')
	if split <= 0 || split == len(entry)-1 {
		return "", refuse("add-host (expected name:target)", entry)
	}
	name, target := entry[:split], entry[split+1:]
	if javaLen(name) > NameMax || !hostEntryRe.MatchString(name) {
		return "", refuse("add-host name", entry)
	}
	if javaLen(target) > NameMax || !hostEntryRe.MatchString(target) {
		return "", refuse("add-host target", entry)
	}
	return entry, nil
}

// RequireDNSServer: an IPv4 or IPv6 literal, never a host name (docker would
// write it into resolv.conf as is). Java: requireDnsServer.
func RequireDNSServer(address string) (string, error) {
	if javaLen(address) > NameMax ||
		!(ipv4LiteralRe.MatchString(address) || ipv6LiteralRe.MatchString(address)) {
		return "", refuse("dns server", address)
	}
	return address, nil
}

// RequireImageID: an image id, with or without "sha256:". Java: requireImageId.
func RequireImageID(id string) (string, error) {
	if !imageIDRe.MatchString(id) {
		return "", refuse("image id", id)
	}
	return id, nil
}

// RequireBuilderContainer: a buildx builder container or the platform's own
// builder, the only exec targets of the constant buildctl calls.
// Java: requireBuilderContainer.
func RequireBuilderContainer(name string) (string, error) {
	if javaLen(name) > NameMax || !(builderContainerRe.MatchString(name) || name == PlatformBuilder) {
		return "", refuse("builder container", name)
	}
	return name, nil
}

// RequireKeepStorageBytes: 0 up to a petabyte. Java: requireKeepStorageBytes.
func RequireKeepStorageBytes(bytes int64) (int64, error) {
	if bytes < 0 || bytes > KeepStorageMax {
		return 0, refuse("keep-storage bytes", fmt.Sprint(bytes))
	}
	return bytes, nil
}
