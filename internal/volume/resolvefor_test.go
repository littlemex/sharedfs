package volume

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	sharedfsv1alpha1 "github.com/littlemex/sharedfs/api/v1alpha1"
	"github.com/littlemex/sharedfs/internal/backend"
)

// A share's verdict may be older than its source volume, which an admin can delete and make again
// under the same name.
func TestResolveForRefusesAnotherSourceThanTheShareWasCheckedWith(t *testing.T) {
	lustre := lustrePV("abc")
	checked, err := Resolve(lustre)
	if err != nil {
		t.Fatal(err)
	}
	other := lustrePV("def")
	zfs := lustrePV("")
	zfs.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: "fsx.openzfs.csi.aws.com", VolumeHandle: "fs-2",
		VolumeAttributes: map[string]string{"DNSName": "z", "ResourceType": "filesystem"}}
	for name, c := range map[string]struct {
		pv       *corev1.PersistentVolume
		path     string
		resolved *sharedfsv1alpha1.ResolvedSource
		reason   string
	}{
		"the same source":                       {lustre, "teams/a", checked.Status(), ""},
		"another directory of the file system":  {other, "teams/a", checked.Status(), sharedfsv1alpha1.ReasonSourceChanged},
		"another file system":                   {zfs, "/", checked.Status(), sharedfsv1alpha1.ReasonSourceChanged},
		"one that cannot mount the directory":   {zfs, "teams/a", nil, sharedfsv1alpha1.ReasonSubPathUnsupported},
		"checked with a driver that is gone":    {lustre, "/", &sharedfsv1alpha1.ResolvedSource{Driver: "gone.example"}, sharedfsv1alpha1.ReasonSourceChanged},
		"a share that was never resolved, root": {zfs, "/", nil, ""},
	} {
		share := &sharedfsv1alpha1.FilesystemShare{}
		share.Spec.Path, share.Status.Resolved = c.path, c.resolved
		src, err := ResolveFor(share, c.pv)
		got := ""
		if se, ok := err.(*SourceError); ok {
			got = se.Reason
		} else if err != nil {
			t.Fatal(err)
		}
		if got != c.reason || (src == nil) != (c.reason != "") {
			t.Errorf("%s: %q, want %q", name, got, c.reason)
		}
	}
}

func TestRecordedAndCapabilities(t *testing.T) {
	gone, ok := Recorded(&sharedfsv1alpha1.ResolvedSource{Driver: "gone.example", VolumeAttributes: map[string]string{"dnsname": "d"}})
	fs, _ := gone.Identity()
	for _, name := range backend.Names() {
		b, _ := backend.Lookup(name)
		if other, _ := b.Identity(map[string]string{"dnsname": "d"}); ok || other == fs {
			t.Errorf("a source of a driver that is gone is taken for one of %s", name)
		}
		if want := name == "fsx.csi.aws.com"; b.Capabilities().SubDirectories != want {
			t.Errorf("%s mounts directories: want %v", name, want)
		}
	}
	if backend.Unknown().Capabilities().SubDirectories {
		t.Error("an unknown driver can do something")
	}
}
