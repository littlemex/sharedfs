package volume

import (
	"encoding/json"
	"flag"
	"os"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sharedfsv1alpha1 "github.com/littlemex/sharedfs/api/v1alpha1"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/rendered.json")

// TestRenderedVolumesDoNotChange pins every object rendered for a source, byte for byte, and the
// identity two shares are compared by. A change here changes what existing clusters get.
func TestRenderedVolumesDoNotChange(t *testing.T) {
	zfs := lustrePV("", "nfsvers=4.1")
	zfs.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: "fsx.openzfs.csi.aws.com", VolumeHandle: "fs-2",
		VolumeAttributes: map[string]string{"DNSName": "Zfs.Example.", "ResourceType": "filesystem", "VolumePath": "fsx", "other": "x"}}
	affinity := lustrePV("abc/sub", "rw", "flock")
	affinity.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
		MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}}}}}}
	sources := []struct {
		name  string
		pv    *corev1.PersistentVolume
		paths []string
	}{
		{"lustre", lustrePV("abc", "flock", "noatime"), []string{"/", "datasets", "teams/golden-ns"}},
		{"lustre-default-mountname", lustrePV(""), []string{"/", "datasets"}},
		{"lustre-affinity", affinity, []string{"/", "a"}},
		{"openzfs", zfs, []string{"/"}},
	}
	share := &sharedfsv1alpha1.FilesystemShare{ObjectMeta: metav1.ObjectMeta{Name: "s", UID: "share-uid"}}
	dir := &sharedfsv1alpha1.FilesystemShareDirectory{ObjectMeta: metav1.ObjectMeta{Name: "d", UID: "dir-uid"}}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "golden-ns", UID: "golden-claim"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("5Gi")}},
		},
	}
	got := map[string]any{}
	for _, s := range sources {
		src, err := Resolve(s.pv)
		if err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		fs, base := src.Identity()
		got[s.name+" identity"] = []string{fs, base}
		got[s.name+" status"] = src.Status()
		for _, p := range s.paths {
			for _, a := range []sharedfsv1alpha1.Access{sharedfsv1alpha1.AccessReadOnly, sharedfsv1alpha1.AccessReadWrite} {
				got[s.name+" "+p+" "+string(a)] = PV(Claim{PVC: pvc, Share: share, Source: src, Access: a, ExpandedPath: p, ClassName: "s-rw"})
			}
			claim := InternalPVC(PreparerName(dir.UID), dir, "system")
			got[s.name+" "+p+" internal"] = []any{claim, InternalPV(PreparerName(dir.UID), dir, src, p, claim)}
		}
	}
	out, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, '\n')
	if *updateGolden {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("testdata/rendered.json", out, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile("testdata/rendered.json")
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != string(out) {
		t.Errorf("rendered volumes differ from testdata/rendered.json; run with -update only for an intended change")
	}
}
