package docker

import (
	"strings"
)

// LabelNamespace is the embedder's label prefix: every label and stamp this
// package writes is under it, and an owner's extra label may not be. It is
// never hard-coded: the runner passes "qits.system.runner.", nothing here
// knows "qits.containers.". Java: spec.LabelNamespace.
type LabelNamespace struct{ prefix string }

// The values of the managed label. Java: LabelNamespace.MANAGED_CONTAINER, MANAGED_VOLUME.
const (
	ManagedContainer = "container"
	ManagedVolume    = "volume"
)

var (
	nsPrefixRe = whole(`[a-z][a-z0-9-]*(\.[a-z][a-z0-9-]*)+\.`)
	nsSuffixRe = whole(`[a-z][a-z0-9-]*(\.[a-z][a-z0-9-]*)*`)
)

// NewLabelNamespace takes a prefix of at least two lower-case segments and a
// trailing dot, "qits.system.runner.". Java: new LabelNamespace(prefix).
func NewLabelNamespace(prefix string) (LabelNamespace, error) {
	if !nsPrefixRe.MatchString(prefix) {
		return LabelNamespace{}, refusal("Invalid label namespace: " + Safely(prefix))
	}
	return LabelNamespace{prefix: prefix}, nil
}

// MustLabelNamespace is NewLabelNamespace for a constant prefix; it panics on
// a refusal.
func MustLabelNamespace(prefix string) LabelNamespace {
	ns, err := NewLabelNamespace(prefix)
	if err != nil {
		panic(err)
	}
	return ns
}

// Prefix answers the prefix, trailing dot included. Java: prefix().
func (n LabelNamespace) Prefix() string { return n.prefix }

// Key is the prefix and a belted suffix. Java: key(suffix).
func (n LabelNamespace) Key(suffix string) (string, error) {
	if !nsSuffixRe.MatchString(suffix) {
		return "", refusal("Invalid label suffix: " + Safely(suffix))
	}
	return n.prefix + suffix, nil
}

func (n LabelNamespace) Managed() string  { return n.prefix + "managed" }  // Java: managed()
func (n LabelNamespace) Owner() string    { return n.prefix + "owner" }    // Java: owner()
func (n LabelNamespace) Workload() string { return n.prefix + "workload" } // Java: workload()
func (n LabelNamespace) Ref() string      { return n.prefix + "ref" }      // Java: ref()
func (n LabelNamespace) Row() string      { return n.prefix + "row" }      // Java: row()
func (n LabelNamespace) Instance() string { return n.prefix + "instance" } // Java: instance()

// ForContainer is the label set of a container a registry row names.
// Java: forContainer (its LinkedHashMap order is irrelevant here: every
// renderer sorts the labels).
func (n LabelNamespace) ForContainer(owner, workload, ref, rowID, instanceID string) (map[string]string, error) {
	checks := []struct {
		key   string
		value string
		belt  func(string) (string, error)
	}{
		{n.Owner(), owner, RequireOwner},
		{n.Workload(), workload, RequireWorkload},
		{n.Ref(), ref, RequireRef},
		{n.Row(), rowID, RequireRef},
		{n.Instance(), instanceID, RequireRef},
	}
	labels := map[string]string{n.Managed(): ManagedContainer}
	for _, c := range checks {
		if _, err := c.belt(c.value); err != nil {
			return nil, err
		}
		labels[c.key] = c.value
	}
	return labels, nil
}

// ForOwnerVolume is the label set of a volume an owner holds. Java: forOwnerVolume.
func (n LabelNamespace) ForOwnerVolume(owner string) (map[string]string, error) {
	if _, err := RequireOwner(owner); err != nil {
		return nil, err
	}
	return map[string]string{n.Managed(): ManagedVolume, n.Owner(): owner}, nil
}

// ForVolume is the label set of a workload's volume. Java: forVolume.
func (n LabelNamespace) ForVolume(owner, workload, ref string) (map[string]string, error) {
	if _, err := RequireOwner(owner); err != nil {
		return nil, err
	}
	if _, err := RequireWorkload(workload); err != nil {
		return nil, err
	}
	if _, err := RequireRef(ref); err != nil {
		return nil, err
	}
	return map[string]string{
		n.Managed(): ManagedVolume, n.Owner(): owner, n.Workload(): workload, n.Ref(): ref,
	}, nil
}

// Owns answers whether a key is inside the namespace, case-insensitively.
// Java: owns (toLowerCase(Locale.ROOT)).
func (n LabelNamespace) Owns(labelKey string) bool {
	return strings.HasPrefix(strings.ToLower(labelKey), n.prefix)
}

// RequireOwnerLabels checks an owner's extra labels: each key's charset, and
// none inside the namespace. Java: requireOwnerLabels.
func (n LabelNamespace) RequireOwnerLabels(extra map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(extra))
	for _, k := range sortedKeys(extra) {
		if _, err := RequireExtraLabelKey(k); err != nil {
			return nil, err
		}
		if n.Owns(k) {
			return nil, refusal("Invalid label key (the " + n.prefix + "namespace is this service's): " + Safely(k))
		}
		out[k] = extra[k]
	}
	return out, nil
}
