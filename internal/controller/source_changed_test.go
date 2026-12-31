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
	"github.com/littlemex/sharedfs/internal/volume"
)

// The share's verdict can be older than its source. With the share held at Ready (nothing
// reconciles it here), a claim is not provisioned from a source that was made again for a driver
// that would leave the directory out.
func TestProvisionerRefusesASourceTheShareWasNotCheckedWith(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, sharedfsv1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	checked := sourcePV("src")
	source, err := volume.Resolve(checked)
	if err != nil {
		t.Fatal(err)
	}
	remade := sourcePV("src")
	remade.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: openzfs, VolumeHandle: "fs-zfs",
		VolumeAttributes: map[string]string{"DNSName": "z.example", "ResourceType": "filesystem"}}
	for name, c := range map[string]struct {
		pv   *corev1.PersistentVolume
		made bool
	}{"the source the share was checked with": {checked, true}, "made again for OpenZFS": {remade, false}} {
		s := share("s", "src", "teams/a", grant("x", sharedfsv1alpha1.AccessReadWrite))
		s.UID = "share-uid"
		s.Status.Resolved = source.Status()
		s.Status.Conditions = []metav1.Condition{{Type: sharedfsv1alpha1.ConditionReady, Status: metav1.ConditionTrue,
			Reason: sharedfsv1alpha1.ReasonResolved, LastTransitionTime: metav1.Now()}}
		class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "s-rw"}, Provisioner: sharedfsv1alpha1.ProvisionerName,
			Parameters: map[string]string{sharedfsv1alpha1.ParameterShare: "s", sharedfsv1alpha1.ParameterShareUID: "share-uid",
				sharedfsv1alpha1.ParameterAccess: string(sharedfsv1alpha1.AccessReadWrite)}}
		if err := controllerutil.SetControllerReference(s, class, scheme); err != nil {
			t.Fatal(err)
		}
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "ns", Labels: map[string]string{grantKey: "x"}}}
		pvc := claim("a", "s-rw")
		pvc.UID = "claim"
		k := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s, c.pv.DeepCopy(), class, ns, pvc).Build()
		r := &ProvisionerReconciler{Client: k, APIReader: k, Recorder: events.NewFakeRecorder(10)}
		if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pvc)}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var pvs corev1.PersistentVolumeList
		if err := k.List(context.Background(), &pvs); err != nil {
			t.Fatal(err)
		}
		if made := len(pvs.Items) == 2; made != c.made {
			t.Errorf("%s: a volume was made: %v, want %v", name, made, c.made)
		}
	}
}
