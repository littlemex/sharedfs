// Package accesspoint is the access-point controller: the only part of sharedfs with AWS
// credentials. It makes, or checks, the S3 Files access point each FilesystemShareAccessPoint
// asks for. It reads what an access point has to be from the FilesystemShare itself, never from
// the request, and only on the file systems it was told about.
package accesspoint

import (
	"crypto/sha256"
	"encoding/hex"

	"k8s.io/apimachinery/pkg/types"

	sharedfsv1alpha1 "github.com/littlemex/sharedfs/api/v1alpha1"
)

// Finalizer holds a FilesystemShareAccessPoint until the access point the controller made for it
// is deleted, which waits until no PersistentVolume names it.
const Finalizer = "sharedfs.io/access-point"

// Name is the name of the request for one path and access of a share: a hash, since share, path
// and access together exceed name limits.
func Name(shareUID types.UID, path string, access sharedfsv1alpha1.Access) string {
	sum := sha256.Sum256([]byte(string(shareUID) + "\x00" + path + "\x00" + string(access)))
	return "fsap-" + hex.EncodeToString(sum[:])[:24]
}
