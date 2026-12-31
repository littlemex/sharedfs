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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sharedfsv1alpha1 "github.com/littlemex/sharedfs/api/v1alpha1"
	"github.com/littlemex/sharedfs/internal/backend"
)

func hexID(prefix string) string {
	const digits = "0123456789abcdef"
	b := make([]byte, 12)
	for i := range b {
		b[i] = digits[rand.Intn(len(digits))]
	}
	return prefix + string(b)
}

func s3Share(fsID, readWrite, readOnly, path string, grants ...sharedfsv1alpha1.Grant) *sharedfsv1alpha1.FilesystemShare {
	return &sharedfsv1alpha1.FilesystemShare{
		ObjectMeta: metav1.ObjectMeta{Name: uniq("s3")},
		Spec: sharedfsv1alpha1.FilesystemShareSpec{
			Source: &sharedfsv1alpha1.ShareSource{S3Files: &sharedfsv1alpha1.AccessPointSource{
				FileSystemID: fsID,
				AccessPoints: sharedfsv1alpha1.AccessPoints{ReadWrite: readWrite, ReadOnly: readOnly},
			}},
			Path:   path,
			Grants: grants,
		},
	}
}

var _ = Describe("FilesystemShare on S3 Files through access points", func() {
	BeforeEach(func() {
		ensureDrivers()
		d := &storagev1.CSIDriver{ObjectMeta: metav1.ObjectMeta{Name: backend.DriverEFS}}
		if err := k8sClient.Create(ctx, d); err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	})

	It("gives each access its own access point in the volume handle, and no attributes", func() {
		fs, rw, ro := hexID("fs-"), hexID("fsap-"), hexID("fsap-")
		ns := namespace("a")
		create(ns)
		s := s3Share(fs, rw, ro, "datasets", grant("a", sharedfsv1alpha1.AccessReadWrite))
		create(s)
		readyShare(s)
		// What sharedfs cannot check is said, not implied.
		Expect(meta.FindStatusCondition(s.Status.Conditions, sharedfsv1alpha1.ConditionAccessPointVerified)).To(
			haveCondition(metav1.ConditionFalse, sharedfsv1alpha1.ReasonUnverified))

		writer, reader := claim(ns.Name, s.Name+"-rw"), claim(ns.Name, s.Name+"-ro")
		create(writer, reader)
		w, r := provisioned(writer), provisioned(reader)
		Expect(w.Spec.CSI.Driver).To(Equal(backend.DriverEFS))
		Expect(w.Spec.CSI.VolumeHandle).To(Equal("s3files:" + fs + "::" + rw))
		Expect(r.Spec.CSI.VolumeHandle).To(Equal("s3files:" + fs + "::" + ro))
		Expect(w.Spec.CSI.VolumeAttributes).To(BeEmpty())
		Expect(w.Spec.MountOptions).To(BeEmpty())
		Expect(r.Spec.MountOptions).To(Equal([]string{"ro"}))
		Expect(w.Spec.ClaimRef.UID).To(Equal(writer.UID))
	})

	It("never gives a read-only claim the read-write access point", func() {
		ns := namespace("a")
		create(ns)
		s := s3Share(hexID("fs-"), hexID("fsap-"), "", "datasets", grant("a", sharedfsv1alpha1.AccessReadWrite))
		create(s)
		readyShare(s)
		reader := claim(ns.Name, s.Name+"-ro")
		create(reader)
		Eventually(eventReasons(reader), timeout, interval).Should(ContainElement(sharedfsv1alpha1.EventUnsupportedClaim))
		neverProvisioned(reader)
	})

	It("refuses what needs more than a fixed, existing access point", func() {
		fs, ap := hexID("fs-"), hexID("fsap-")
		for name, change := range map[string]func(*sharedfsv1alpha1.FilesystemShare){
			"per namespace": func(s *sharedfsv1alpha1.FilesystemShare) { s.Spec.Path = "teams/{namespace}" },
			"provision": func(s *sharedfsv1alpha1.FilesystemShare) {
				s.Spec.Provision = &sharedfsv1alpha1.Provision{GID: 1, Mode: "2770"}
			},
			"both sources": func(s *sharedfsv1alpha1.FilesystemShare) { s.Spec.PersistentVolumeRef.Name = "pv" },
			"no source":    func(s *sharedfsv1alpha1.FilesystemShare) { s.Spec.Source = nil },
			"made access points, owned by root": func(s *sharedfsv1alpha1.FilesystemShare) {
				s.Spec.Source.S3Files.AccessPoints = sharedfsv1alpha1.AccessPoints{}
				s.Spec.Path, s.Spec.Provision = "teams/a", &sharedfsv1alpha1.Provision{GID: 1, Mode: "2770"}
			},
			"made access points, with a quota": func(s *sharedfsv1alpha1.FilesystemShare) {
				inodes := int64(10)
				s.Spec.Source.S3Files.AccessPoints = sharedfsv1alpha1.AccessPoints{}
				s.Spec.Path, s.Spec.Provision = "teams/a", &sharedfsv1alpha1.Provision{UID: 1, GID: 1, Mode: "2770",
					Quota: &sharedfsv1alpha1.Quota{Inodes: &inodes}}
			},
			"same access point": func(s *sharedfsv1alpha1.FilesystemShare) { s.Spec.Source.S3Files.AccessPoints.ReadOnly = ap },
			"a handle smuggled in the id": func(s *sharedfsv1alpha1.FilesystemShare) {
				s.Spec.Source.S3Files.FileSystemID = fs + ":/"
			},
		} {
			s := s3Share(fs, ap, "", "datasets", grant("a", sharedfsv1alpha1.AccessReadOnly))
			change(s)
			err := k8sClient.Create(ctx, s)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%s: %v", name, err)
		}
	})

	It("keeps the source immutable", func() {
		s := s3Share(hexID("fs-"), hexID("fsap-"), "", "datasets", grant("a", sharedfsv1alpha1.AccessReadOnly))
		create(s)
		readyShare(s)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(s), s)).To(Succeed())
		s.Spec.Source.S3Files.AccessPoints.ReadWrite = hexID("fsap-")
		Expect(apierrors.IsInvalid(k8sClient.Update(ctx, s))).To(BeTrue())
	})

	It("does not let one access point stand for two paths", func() {
		fs, ap := hexID("fs-"), hexID("fsap-")
		first := s3Share(fs, ap, "", "datasets", grant("a", sharedfsv1alpha1.AccessReadOnly))
		create(first)
		readyShare(first)
		time.Sleep(1100 * time.Millisecond) // a later creation second
		second := s3Share(fs, ap, "", "models", grant("a", sharedfsv1alpha1.AccessReadOnly))
		create(second)
		refused := haveCondition(metav1.ConditionFalse, sharedfsv1alpha1.ReasonOverlappingShare)
		Eventually(readyOf(second), timeout, interval).Should(refused)
		// The same access point under another file system, and as the other kind of access.
		third := s3Share(hexID("fs-"), ap, "", "datasets", grant("a", sharedfsv1alpha1.AccessReadOnly))
		fourth := s3Share(fs, hexID("fsap-"), ap, "datasets", grant("a", sharedfsv1alpha1.AccessReadOnly))
		create(third, fourth)
		Eventually(readyOf(third), timeout, interval).Should(refused)
		Eventually(readyOf(fourth), timeout, interval).Should(refused)
		// The share that was there first is not stopped by the later ones.
		Consistently(readyOf(first), 2*time.Second, interval).Should(haveCondition(metav1.ConditionTrue, sharedfsv1alpha1.ReasonResolved))
	})

	It("guards overlap by the declared paths", func() {
		fs := hexID("fs-")
		outer := s3Share(fs, hexID("fsap-"), "", "teams", grant("a", sharedfsv1alpha1.AccessReadWrite))
		create(outer)
		readyShare(outer)
		inner := s3Share(fs, hexID("fsap-"), "", "teams/a", grant("b", sharedfsv1alpha1.AccessReadWrite))
		create(inner)
		// Which of the two gives way depends on which was first, to the second: exactly one does.
		reason := func(g Gomega, s *sharedfsv1alpha1.FilesystemShare) string {
			c := readyOf(s)(g)
			g.Expect(c).NotTo(BeNil())
			return c.Reason
		}
		Eventually(func(g Gomega) []string {
			return []string{reason(g, outer), reason(g, inner)}
		}, timeout, interval).Should(ConsistOf(sharedfsv1alpha1.ReasonResolved, sharedfsv1alpha1.ReasonOverlappingShare))
	})

	It("does not accept a source PersistentVolume of the EFS driver", func() {
		src := sourcePV(uniq("efs"))
		src.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: backend.DriverEFS, VolumeHandle: hexID("fs-")}
		s := share(uniq("efs"), src.Name, "/", grant("a", sharedfsv1alpha1.AccessReadOnly))
		create(src, s)
		Eventually(readyOf(s), timeout, interval).Should(haveCondition(metav1.ConditionFalse, sharedfsv1alpha1.ReasonUnsupportedDriver))
	})
})
