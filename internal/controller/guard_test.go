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
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sharedfsv1alpha1 "github.com/littlemex/sharedfs/api/v1alpha1"
	"github.com/littlemex/sharedfs/internal/backend"
	"github.com/littlemex/sharedfs/internal/volume"
)

// installGuard applies config/policy as deployed: with the sharedfs- name prefix, and one file
// system listed for access points.
func installGuard(listed string) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "policy", "controller_guard.yaml"))
	Expect(err).NotTo(HaveOccurred())
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := decoder.Decode(u); err == io.EOF {
			break
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
		u.SetName("sharedfs-" + u.GetName())
		switch u.GetKind() {
		case "ConfigMap":
			u.SetNamespace(controllerNamespace)
			Expect(unstructured.SetNestedField(u.Object, listed, "data", "accessPointFileSystems")).To(Succeed())
		case "ValidatingAdmissionPolicyBinding":
			name, _, _ := unstructured.NestedString(u.Object, "spec", "policyName")
			Expect(unstructured.SetNestedField(u.Object, "sharedfs-"+name, "spec", "policyName")).To(Succeed())
		}
		if err := k8sClient.Create(ctx, u); err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	}
}

var _ = Describe("The guard on the controller's volumes", func() {
	const listed = "fs-00000000000000aa"

	It("allows an access point of a listed file system and nothing wider", func() {
		installGuard(listed)
		const user = "system:serviceaccount:sharedfs-system:sharedfs-controller-manager"
		role := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "guard-test"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
			Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: user}},
		}
		if err := k8sClient.Create(ctx, role); err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
		as := rest.CopyConfig(cfg)
		as.Impersonate = rest.ImpersonationConfig{UserName: user}
		asController, err := client.New(as, client.Options{})
		Expect(err).NotTo(HaveOccurred())

		newVolume := func(change func(*corev1.PersistentVolume)) *corev1.PersistentVolume {
			pv := &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: uniq("sfs-guard"),
					Annotations: map[string]string{volume.AnnotationProvisionedBy: sharedfsv1alpha1.ProvisionerName}},
				Spec: corev1.PersistentVolumeSpec{
					Capacity:    corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
					ClaimRef:    &corev1.ObjectReference{Namespace: "x", Name: "c", UID: "u"},
					PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
						Driver: backend.DriverEFS, VolumeHandle: "s3files:" + listed + "::fsap-00000000000000bb",
					}},
				},
			}
			change(pv)
			return pv
		}
		dryRun := func(change func(*corev1.PersistentVolume)) error {
			return asController.Create(ctx, newVolume(change), client.DryRunAll)
		}
		// A policy takes a moment to act: wait for a refusal before believing an acceptance.
		Eventually(func() error {
			return dryRun(func(pv *corev1.PersistentVolume) {
				pv.Spec.CSI.VolumeHandle = "s3files:fs-00000000000000cc::fsap-00000000000000bb"
			})
		}, timeout, interval).Should(MatchError(ContainSubstring("accessPointFileSystems")))
		// And the other policy, which most of the refusals below come from.
		Eventually(func() error {
			return dryRun(func(pv *corev1.PersistentVolume) { pv.Spec.ClaimRef = nil })
		}, timeout, interval).Should(MatchError(ContainSubstring("its own CSI volumes")))
		Expect(dryRun(func(*corev1.PersistentVolume) {})).To(Succeed())
		Expect(dryRun(func(pv *corev1.PersistentVolume) { pv.Spec.MountOptions = []string{"ro"} })).To(Succeed())

		for name, change := range map[string]func(*corev1.PersistentVolume){
			"the whole file system": func(pv *corev1.PersistentVolume) { pv.Spec.CSI.VolumeHandle = "s3files:" + listed },
			"a sub-path": func(pv *corev1.PersistentVolume) {
				pv.Spec.CSI.VolumeHandle = "s3files:" + listed + ":/:fsap-00000000000000bb"
			},
			"another type": func(pv *corev1.PersistentVolume) {
				pv.Spec.CSI.VolumeHandle = strings.Replace(pv.Spec.CSI.VolumeHandle, "s3files:", "efs:", 1)
			},
			"attributes": func(pv *corev1.PersistentVolume) {
				pv.Spec.CSI.VolumeAttributes = map[string]string{"encryptInTransit": "false"}
			},
			"mount options": func(pv *corev1.PersistentVolume) {
				pv.Spec.MountOptions = []string{"accesspoint=fsap-00000000000000dd"}
			},
			"no claim": func(pv *corev1.PersistentVolume) { pv.Spec.ClaimRef = nil },
			"another provisioner": func(pv *corev1.PersistentVolume) {
				pv.Annotations[volume.AnnotationProvisionedBy] = backend.DriverEFS
			},
		} {
			Expect(dryRun(change)).To(MatchError(ContainSubstring("its own CSI volumes")), name)
		}

		// Taking the file system off the list must not stop what revocation does: patching the volume.
		pv := newVolume(func(*corev1.PersistentVolume) {})
		Expect(asController.Create(ctx, pv)).To(Succeed())
		var guard corev1.ConfigMap
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: controllerNamespace, Name: "sharedfs-guard"}, &guard)).To(Succeed())
		guard.Data["accessPointFileSystems"] = ""
		Expect(k8sClient.Update(ctx, &guard)).To(Succeed())
		Eventually(func() error { return dryRun(func(*corev1.PersistentVolume) {}) }, timeout, interval).ShouldNot(Succeed())
		patch := client.MergeFrom(pv.DeepCopy())
		pv.Annotations[sharedfsv1alpha1.AnnotationWithdrawAfter] = "2030-01-01T00:00:00Z"
		Expect(asController.Patch(ctx, pv, patch)).To(Succeed())
		Expect(asController.Delete(ctx, pv)).To(Succeed())
	})
})
