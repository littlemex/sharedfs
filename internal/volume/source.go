package volume

import (
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	sharedfsv1alpha1 "github.com/littlemex/sharedfs/api/v1alpha1"
	"github.com/littlemex/sharedfs/internal/backend"
	"github.com/littlemex/sharedfs/internal/sharepath"
)

// Source is the allow-listed copy of a source PersistentVolume that generated volumes are built
// from.
type Source struct {
	Backend          backend.Backend
	VolumeHandle     string
	VolumeAttributes map[string]string
	// MountOptions are the source's options without rw or ro, so each generated volume decides
	// its own access.
	MountOptions []string
	Capacity     resource.Quantity
	// NodeAffinity of the source, so pods land only where the file system is reachable.
	NodeAffinity *corev1.VolumeNodeAffinity
	// Reserved reports whether the source is bound or reserved with claimRef.
	Reserved bool
	// ReservedFor is the namespace the source is bound or reserved to, if any.
	ReservedFor string
	// Bound reports whether the reservation names a claim by UID, as a bound volume does.
	Bound bool
}

// SourceError is why a source PersistentVolume cannot be distributed. Reason is a
// FilesystemShare Ready reason.
type SourceError struct {
	Reason  string
	Message string
}

func (e *SourceError) Error() string { return e.Reason + ": " + e.Message }

// Resolve reads a source PersistentVolume. Annotations (for example
// pv.kubernetes.io/provisioned-by) and the reclaim policy are never copied.
func Resolve(pv *corev1.PersistentVolume) (*Source, error) {
	if IsGenerated(pv) {
		return nil, &SourceError{sharedfsv1alpha1.ReasonSourceIsGenerated,
			fmt.Sprintf("%s was created by sharedfs; name the original PersistentVolume", pv.Name)}
	}
	csi := pv.Spec.CSI
	if csi == nil {
		return nil, &SourceError{sharedfsv1alpha1.ReasonSourceNotCSI, fmt.Sprintf("%s is not a CSI volume", pv.Name)}
	}
	b, ok := backend.Lookup(csi.Driver)
	if !ok {
		return nil, &SourceError{sharedfsv1alpha1.ReasonUnsupportedDriver,
			fmt.Sprintf("driver %q is not supported; supported: %s", csi.Driver, strings.Join(backend.Names(), ", "))}
	}
	if csi.VolumeHandle == "" {
		return nil, &SourceError{sharedfsv1alpha1.ReasonInvalidSource, fmt.Sprintf("%s has no volumeHandle", pv.Name)}
	}
	attrs, missing := b.Attributes(csi.VolumeAttributes)
	if len(missing) > 0 {
		return nil, &SourceError{sharedfsv1alpha1.ReasonInvalidSource,
			fmt.Sprintf("%s lacks volumeAttributes %s that %s mounts from", pv.Name, strings.Join(missing, ", "), b.Driver())}
	}
	capacity, ok := pv.Spec.Capacity[corev1.ResourceStorage]
	if !ok || capacity.IsZero() {
		return nil, &SourceError{sharedfsv1alpha1.ReasonInvalidSource, fmt.Sprintf("%s has no storage capacity", pv.Name)}
	}
	s := &Source{
		Backend:          b,
		VolumeHandle:     csi.VolumeHandle,
		VolumeAttributes: attrs,
		MountOptions:     slices.DeleteFunc(slices.Clone(pv.Spec.MountOptions), isAccessOption),
		Capacity:         capacity,
		NodeAffinity:     pv.Spec.NodeAffinity.DeepCopy(),
	}
	if ref := pv.Spec.ClaimRef; ref != nil && ref.Name != "" {
		s.Reserved, s.ReservedFor, s.Bound = true, ref.Namespace, ref.UID != ""
	}
	return s, nil
}

// ResolveFor reads the source of a share that was found Ready, for something that is about to be
// mounted from it. It refuses a source that is not the file system the share was checked with, or
// that cannot mount the share's directory: the verdict may be older than the volume, and what such
// a source would render is another directory than the share gives, up to the whole file system.
func ResolveFor(share *sharedfsv1alpha1.FilesystemShare, pv *corev1.PersistentVolume) (*Source, error) {
	src, err := Resolve(pv)
	if err != nil {
		return nil, err
	}
	if err := CheckResolved(share, src); err != nil {
		return nil, err
	}
	return src, nil
}

// CheckResolved refuses a source that is not the file system the share was checked with, or that
// cannot mount the share's directory (see ResolveFor).
func CheckResolved(share *sharedfsv1alpha1.FilesystemShare, src *Source) error {
	if share.Spec.Path != sharepath.Root && !src.Backend.Capabilities().SubDirectories {
		return &SourceError{sharedfsv1alpha1.ReasonSubPathUnsupported,
			fmt.Sprintf("driver %s cannot mount a directory below the root", src.Backend.Driver())}
	}
	if res := share.Status.Resolved; res != nil {
		checked, _ := Recorded(res)
		wasFS, wasBase := checked.Identity()
		if fs, base := src.Identity(); fs != wasFS || base != wasBase {
			return &SourceError{sharedfsv1alpha1.ReasonSourceChanged,
				"the source is another file system than the share was checked with"}
		}
	}
	return nil
}

// Status is the informational copy shown on the FilesystemShare.
func (s *Source) Status() *sharedfsv1alpha1.ResolvedSource {
	return &sharedfsv1alpha1.ResolvedSource{
		Driver:           s.Backend.Driver(),
		VolumeHandle:     s.VolumeHandle,
		VolumeAttributes: s.VolumeAttributes,
		MountOptions:     s.MountOptions,
		Capacity:         s.Capacity,
	}
}

// Identity names the file system the source mounts, so shares on the same file system can be
// compared whatever PersistentVolume they name (see backend.Backend).
func (s *Source) Identity() (fs string, base string) {
	return s.Backend.Identity(s.VolumeAttributes)
}

// FromSpec is the source a share names itself (spec.source). There is no PersistentVolume to
// copy from or to reserve. Whoever may create PersistentVolumes can mount it, and so can a claim
// that binds an unreserved static volume of the same file system, which nothing here looks for.
func FromSpec(spec *sharedfsv1alpha1.ShareSource) (*Source, error) {
	ap := spec.S3Files
	if ap == nil {
		return nil, &SourceError{sharedfsv1alpha1.ReasonInvalidSource, "spec.source names no file system"}
	}
	b := backend.S3Files()
	if ap.AccessPoints.ReadWrite == "" && ap.AccessPoints.ReadOnly == "" {
		b = backend.S3FilesManaged()
	}
	attrs, missing := b.Attributes(map[string]string{
		backend.AttributeFileSystemID: ap.FileSystemID,
		backend.AttributeReadWrite:    ap.AccessPoints.ReadWrite,
		backend.AttributeReadOnly:     ap.AccessPoints.ReadOnly,
	})
	if len(missing) > 0 {
		return nil, &SourceError{sharedfsv1alpha1.ReasonInvalidSource, "spec.source lacks " + strings.Join(missing, ", ")}
	}
	return &Source{Backend: b, VolumeHandle: "s3files:" + ap.FileSystemID, VolumeAttributes: attrs, Reserved: true}, nil
}

// Recorded rebuilds, from the copy a share shows in its status, what is needed to compare and
// judge a source that is gone or has changed. It reports false for a driver that is not
// supported; the source returned then matches no supported one.
func Recorded(res *sharedfsv1alpha1.ResolvedSource) (*Source, bool) {
	b, ok := backend.Lookup(res.Driver)
	if res.Driver == backend.DriverEFS {
		// Only spec.source records this driver: a source PersistentVolume of it never resolves.
		b, ok = backend.S3Files(), true
		if res.VolumeAttributes[backend.AttributeReadWrite] == "" && res.VolumeAttributes[backend.AttributeReadOnly] == "" {
			b = backend.S3FilesManaged()
		}
	}
	if !ok {
		b = backend.Unknown()
	}
	return &Source{Backend: b, VolumeAttributes: res.VolumeAttributes}, ok
}

func isAccessOption(o string) bool { return o == mountOptionReadOnly || o == mountOptionReadWrite }
