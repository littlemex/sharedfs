/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	sharedfsv1alpha1 "github.com/littlemex/sharedfs/api/v1alpha1"
)

// Where verification is required, a listed access point makes a volume only once it has been
// checked and found to be the one the share names.
func TestListedAccessPointWaitsForTheCheck(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, sharedfsv1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	const id = "fsap-0123456789abcdef0"
	for name, c := range map[string]struct {
		require bool
		checked string // the access point found Ready, or none
		made    bool
	}{
		"not looked at":                      {true, "", false},
		"looked at":                          {true, id, true},
		"another access point was looked at": {true, "fsap-0fedcba9876543210", false},
		"not required":                       {false, "", true},
	} {
		s := s3Share("fs-0123456789abcdef0", id, "", "datasets", grant("x", sharedfsv1alpha1.AccessReadWrite))
		s.Name, s.UID = "s", "share-uid"
		s.Spec.Source.S3Files.AccessPoints = sharedfsv1alpha1.AccessPoints{ReadWrite: id}
		class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "s-rw"}, Provisioner: sharedfsv1alpha1.ProvisionerName,
			Parameters: map[string]string{sharedfsv1alpha1.ParameterShare: "s", sharedfsv1alpha1.ParameterShareUID: "share-uid",
				sharedfsv1alpha1.ParameterAccess: string(sharedfsv1alpha1.AccessReadWrite)}}
		if err := controllerutil.SetControllerReference(s, class, scheme); err != nil {
			t.Fatal(err)
		}
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "ns", Labels: map[string]string{grantKey: "x"}}}
		pvc := claim("a", "s-rw")
		pvc.UID = "claim"
		k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s, class, ns, pvc).
			WithStatusSubresource(&sharedfsv1alpha1.FilesystemShareAccessPoint{}).Build()
		ctx := context.Background()
		src, bad, err := shareSource(ctx, k, s)
		if err != nil || bad != nil {
			t.Fatal(err, bad)
		}
		s.Status.Resolved = src.Status()
		s.Status.Conditions = []metav1.Condition{{Type: sharedfsv1alpha1.ConditionReady, Status: metav1.ConditionTrue,
			Reason: sharedfsv1alpha1.ReasonResolved, LastTransitionTime: metav1.Now()}}
		if err := k.Update(ctx, s); err != nil {
			t.Fatal(err)
		}
		if c.checked != "" {
			ap, err := accessPointRequest(ctx, k, s, "", s.Spec.Path, sharedfsv1alpha1.AccessReadWrite)
			if err != nil {
				t.Fatal(err)
			}
			ap.Status.AccessPointID = c.checked
			ap.Status.Conditions = []metav1.Condition{{Type: sharedfsv1alpha1.ConditionReady, Status: metav1.ConditionTrue,
				Reason: "Verified", LastTransitionTime: metav1.Now()}}
			if err := k.Status().Update(ctx, ap); err != nil {
				t.Fatal(err)
			}
		}
		r := &ProvisionerReconciler{Client: k, APIReader: k, Recorder: events.NewFakeRecorder(10),
			RequireVerifiedAccessPoints: c.require}
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pvc)}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var pvs corev1.PersistentVolumeList
		if err := k.List(ctx, &pvs); err != nil {
			t.Fatal(err)
		}
		if made := len(pvs.Items) == 1; made != c.made {
			t.Errorf("%s: a volume was made: %v, want %v", name, made, c.made)
		}
	}
}
