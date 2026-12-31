package backend

import (
	"maps"

	corev1 "k8s.io/api/core/v1"

	sharedfsv1alpha1 "github.com/littlemex/sharedfs/api/v1alpha1"
)

// DriverEFS is the EFS CSI driver, which also mounts S3 Files.
const DriverEFS = "efs.csi.aws.com"

// The attributes of an access-point source. They are what sharedfs records and compares; none
// is given to the driver as a volumeAttribute, which it would refuse.
const (
	AttributeFileSystemID = "fileSystemId"
	AttributeReadWrite    = "readWrite"
	AttributeReadOnly     = "readOnly"
)

// typeS3Files is the file system type in the driver's volume handle.
const typeS3Files = "s3files"

// accessPoint mounts through access points an admin made. Unlike a mounted backend, the mount
// target is the volumeHandle (aws-efs-csi-driver pkg/driver/node.go parseVolumeHandle:
// "<type>:<file system>:<sub-path>:<access point>"), so every volume of one share and access has
// the same handle.
type accessPoint struct {
	// managed: the access-point controller makes one for each path and access, so a source that
	// names none has whatever a claim asks for.
	managed bool
}

// S3Files is the backend of Amazon S3 Files sources. It is not one a source PersistentVolume can
// select: it comes from spec.source only.
func S3Files() Backend { return accessPoint{} }

// S3FilesManaged is the backend of an S3 Files source that names no access points.
func S3FilesManaged() Backend { return accessPoint{managed: true} }

func (accessPoint) Driver() string { return DriverEFS }

func (accessPoint) Attributes(attrs map[string]string) (map[string]string, []string) {
	out := map[string]string{}
	var missing []string
	if v := attrs[AttributeFileSystemID]; v != "" {
		out[AttributeFileSystemID] = v
	} else {
		missing = append(missing, AttributeFileSystemID)
	}
	for _, k := range []string{AttributeReadWrite, AttributeReadOnly} {
		if v := attrs[k]; v != "" {
			out[k] = v
		}
	}
	return out, missing
}

// Identity is the file system. Access points do not say where they are rooted, so there is no
// base: shares are compared by the paths they declare.
func (accessPoint) Identity(attrs map[string]string) (string, string) {
	return DriverEFS + "|" + typeS3Files + "|" + attrs[AttributeFileSystemID], ""
}

// Capabilities: a share's path may name a directory (the access point's root), but the access
// points exist already: nothing is expanded per namespace and nothing is created.
func (a accessPoint) Capabilities() Capabilities {
	return Capabilities{SubDirectories: true, PerNamespace: a.managed, Provision: a.managed, AccessPoints: a.managed}
}

func (accessPoint) AccessMode() corev1.PersistentVolumeAccessMode { return corev1.ReadWriteMany }

// Has never falls back: a read-only claim is not given the read-write access point.
func (a accessPoint) Has(attrs map[string]string, access sharedfsv1alpha1.Access) bool {
	return a.managed || attrs[attributeOf(access)] != ""
}

// WithAccessPoint is attrs with the access point of one access filled in.
func WithAccessPoint(attrs map[string]string, access sharedfsv1alpha1.Access, id string) map[string]string {
	out := maps.Clone(attrs)
	out[attributeOf(access)] = id
	return out
}

func attributeOf(access sharedfsv1alpha1.Access) string {
	if access == sharedfsv1alpha1.AccessReadOnly {
		return AttributeReadOnly
	}
	return AttributeReadWrite
}

// VolumeSource names the file system and the access point in the handle. Encryption in transit is
// the driver's default and cannot be turned off for S3 Files.
func (a accessPoint) VolumeSource(attrs map[string]string, _, _ string, access sharedfsv1alpha1.Access) *corev1.CSIPersistentVolumeSource {
	return &corev1.CSIPersistentVolumeSource{
		Driver:       DriverEFS,
		VolumeHandle: typeS3Files + ":" + attrs[AttributeFileSystemID] + "::" + attrs[attributeOf(access)],
	}
}
