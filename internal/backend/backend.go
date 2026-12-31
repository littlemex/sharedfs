// Package backend is what differs between the kinds of file system sharedfs can distribute:
// which attributes of a source are read, how a file system is told apart from another, what it
// can do, and how a volume of it is rendered. It is a small in-tree interface, not a plugin
// system: every implementation is a safety claim checked against its driver (see package driver).
// It is pure: no client calls.
package backend

import (
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	sharedfsv1alpha1 "github.com/littlemex/sharedfs/api/v1alpha1"
	"github.com/littlemex/sharedfs/internal/driver"
	"github.com/littlemex/sharedfs/internal/sharepath"
)

// Backend is one kind of source. attrs are always the ones Attributes kept.
type Backend interface {
	// Driver is the CSI driver's name.
	Driver() string
	// Attributes returns the attributes of a source that are read, and the required ones that
	// are missing.
	Attributes(attrs map[string]string) (map[string]string, []string)
	// Identity names the file system, and the directory below its root the source points at.
	Identity(attrs map[string]string) (fs, base string)
	// Capabilities says what this kind of source can do.
	Capabilities() Capabilities
	// AccessMode is the first access mode of its volumes, the one kubelet passes to the driver.
	AccessMode() corev1.PersistentVolumeAccessMode
	// Has reports whether the source can be mounted with the access at all.
	Has(attrs map[string]string, access sharedfsv1alpha1.Access) bool
	// VolumeSource mounts the expanded path with the access. handle identifies the volume; a
	// backend whose driver reads the mount target from the handle does not use it.
	VolumeSource(attrs map[string]string, handle, expanded string, access sharedfsv1alpha1.Access) *corev1.CSIPersistentVolumeSource
}

// Capabilities is what a backend can do. A share asking for more is refused, never served with
// less.
type Capabilities struct {
	// SubDirectories: a directory below the file system root can be mounted on its own.
	SubDirectories bool
	// PerNamespace: a path with {namespace} can be mounted for each namespace.
	PerNamespace bool
	// Provision: the directory can be created by a preparer pod, and limited by a quota.
	Provision bool
	// AccessPoints: each path and access needs an access point made before it can be mounted.
	AccessPoints bool
}

// Lookup returns the backend of a CSI driver.
func Lookup(name string) (Backend, bool) {
	p, ok := driver.Lookup(name)
	if !ok {
		return nil, false
	}
	return mounted{p}, true
}

// Names lists the supported driver names.
func Names() []string { return driver.Names() }

// Unknown stands for a driver that is not supported (any more): it has no name and can do
// nothing, so a recorded source of one compares equal to no supported source.
func Unknown() Backend { return mounted{} }

// mounted is a file system whose driver builds the mount source from volumeAttributes, and, where
// the driver can, mounts a directory named by one of them (see driver.Profile).
type mounted struct{ profile driver.Profile }

func (m mounted) Driver() string { return m.profile.Name }

func (m mounted) Attributes(attrs map[string]string) (map[string]string, []string) {
	return m.profile.Attributes(attrs)
}

func (m mounted) Capabilities() Capabilities {
	return Capabilities{SubDirectories: m.profile.SubPath != nil, PerNamespace: m.profile.SubPath != nil, Provision: true}
}

func (m mounted) AccessMode() corev1.PersistentVolumeAccessMode { return m.profile.AccessMode }

// Identity is the driver, its attributes other than the sub-path one, and the sub-path
// attribute's value, which may itself point below the root.
func (m mounted) Identity(attrs map[string]string) (string, string) {
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		if m.profile.SubPath == nil || k != m.profile.SubPath.Attribute {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var b strings.Builder
	b.WriteString(m.profile.Name)
	for _, k := range keys {
		// DNS names are case-insensitive and may end in a dot.
		b.WriteString("|" + k + "=" + strings.TrimSuffix(strings.ToLower(attrs[k]), "."))
	}
	return b.String(), m.subPathBase(attrs)
}

func (m mounted) subPathBase(attrs map[string]string) string {
	if m.profile.SubPath == nil {
		return ""
	}
	if v, ok := attrs[m.profile.SubPath.Attribute]; ok && v != "" {
		return v
	}
	return m.profile.SubPath.Default
}

// Has: a source PersistentVolume is mounted either way; read-only is a mount option.
func (m mounted) Has(map[string]string, sharedfsv1alpha1.Access) bool { return true }

// VolumeSource carries no fsType, so the CSIDriver's fsGroup handling never applies a recursive
// chown.
func (m mounted) VolumeSource(attrs map[string]string, handle, expanded string, _ sharedfsv1alpha1.Access) *corev1.CSIPersistentVolumeSource {
	out := maps.Clone(attrs)
	if expanded != sharepath.Root && m.profile.SubPath != nil {
		out[m.profile.SubPath.Attribute] = sharepath.Join(m.subPathBase(attrs), expanded)
	}
	return &corev1.CSIPersistentVolumeSource{Driver: m.profile.Name, VolumeHandle: handle, VolumeAttributes: out}
}
