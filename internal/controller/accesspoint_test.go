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
	"errors"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	sharedfsv1alpha1 "github.com/littlemex/sharedfs/api/v1alpha1"
	"github.com/littlemex/sharedfs/internal/accesspoint"
	"github.com/littlemex/sharedfs/internal/backend"
)

// fakeAWS holds access points, as S3 Files was seen to behave (docs/release-gates.md): a token that made an access
// point which still exists is refused, not answered with that access point, and the list carries the Name tag as the
// name. `unlisted` is how many times the list does not show one yet.
type fakeAWS struct {
	mu      sync.Mutex
	points  map[string]accesspoint.Info
	tokens  map[string]string
	asked   []accesspoint.Request
	deleted []string
	fail    error

	unlisted int
}

func newFakeAWS() *fakeAWS {
	return &fakeAWS{points: map[string]accesspoint.Info{}, tokens: map[string]string{}}
}

func (f *fakeAWS) Create(_ context.Context, r accesspoint.Request) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, r)
	if id, ok := f.tokens[r.Token]; ok {
		if _, there := f.points[id]; there {
			return "", errors.New("ConflictException: an access point already exists with this clientToken: " + id)
		}
	}
	id := hexID("fsap-")
	f.tokens[r.Token] = id
	f.points[id] = accesspoint.Info{ID: id, FileSystemID: r.FileSystemID, Root: r.Root, User: r.User, Available: true}
	return id, nil
}

func (f *fakeAWS) Describe(_ context.Context, id string) (accesspoint.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return accesspoint.Info{}, f.fail
	}
	info, ok := f.points[id]
	if !ok {
		return accesspoint.Info{}, accesspoint.ErrNotFound
	}
	return info, nil
}

func (f *fakeAWS) Find(_ context.Context, fileSystemID, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unlisted > 0 {
		f.unlisted--
		return "", nil
	}
	for token, id := range f.tokens {
		if info, ok := f.points[id]; ok && "sharedfs-"+token == name && info.FileSystemID == fileSystemID {
			return id, nil
		}
	}
	return "", nil
}

func (f *fakeAWS) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, id)
	delete(f.points, id)
	return nil
}

var _ = Describe("The access-point controller", func() {
	var (
		aws *fakeAWS
		fs  string
		r   *accesspoint.Reconciler
	)
	BeforeEach(func() {
		ensureDrivers()
		d := &storagev1.CSIDriver{ObjectMeta: metav1.ObjectMeta{Name: backend.DriverEFS}}
		if err := k8sClient.Create(ctx, d); err != nil && !apierrors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
		aws, fs = newFakeAWS(), hexID("fs-")
		r = &accesspoint.Reconciler{Client: k8sClient, Live: k8sClient, AWS: aws, FileSystems: []string{fs}}
	})

	requests := func(s *sharedfsv1alpha1.FilesystemShare) []sharedfsv1alpha1.FilesystemShareAccessPoint {
		var list sharedfsv1alpha1.FilesystemShareAccessPointList
		Expect(k8sClient.List(ctx, &list, client.MatchingLabels{sharedfsv1alpha1.LabelShareUID: string(s.UID)})).To(Succeed())
		return list.Items
	}
	serve := func(name string) {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
		Expect(err).NotTo(HaveOccurred())
	}
	managed := func(path string) *sharedfsv1alpha1.FilesystemShare {
		s := s3Share(fs, "", "", path, grant("a", sharedfsv1alpha1.AccessReadWrite))
		s.Spec.Provision = &sharedfsv1alpha1.Provision{UID: 1000, GID: 1000, Mode: "2770"}
		return s
	}

	It("makes one access point for each namespace and access, from the share alone", func() {
		ns := namespace("a")
		create(ns)
		s := managed("teams/{namespace}")
		create(s)
		readyShare(s)
		writer, reader := claim(ns.Name, s.Name+"-rw"), claim(ns.Name, s.Name+"-ro")
		create(writer, reader)
		Eventually(func() int { return len(requests(s)) }, timeout, interval).Should(Equal(2))
		neverProvisioned(writer) // nothing is mounted before the access point is checked

		for _, ap := range requests(s) {
			serve(ap.Name)
		}
		w, ro := provisioned(writer), provisioned(reader)
		Expect(w.Spec.CSI.VolumeHandle).To(HavePrefix("s3files:" + fs + "::fsap-"))
		Expect(ro.Spec.CSI.VolumeHandle).NotTo(Equal(w.Spec.CSI.VolumeHandle))
		Expect(ro.Spec.MountOptions).To(Equal([]string{"ro"}))
		Expect(aws.asked).To(HaveLen(2))
		for _, a := range aws.asked {
			Expect(a.Root).To(Equal("/teams/" + ns.Name))
			Expect(a.User).To(Equal(&accesspoint.User{UID: 1000, GID: 1000}))
			Expect(a.Mode).To(Equal("2770"))
		}
		// The directory record still pins the namespace.
		var dir sharedfsv1alpha1.FilesystemShareDirectory
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: DirectoryName(s.UID, ns.Name)}, &dir)).To(Succeed())
		Expect(dir.Spec.NamespaceUID).To(Equal(ns.UID))
	})

	It("finds the one it made and did not record, and makes no second one", func() {
		for _, unlisted := range []int{0, 1} {
			ns := namespace("a")
			create(ns)
			s := managed("teams/{namespace}")
			create(s)
			readyShare(s)
			pvc := claim(ns.Name, s.Name+"-rw")
			create(pvc)
			Eventually(func() int { return len(requests(s)) }, timeout, interval).Should(Equal(1))
			name := requests(s)[0].Name
			serve(name)
			before := len(aws.points)

			// The record of what was made is lost, as a restart between the call and the write would lose it.
			ap := requests(s)[0]
			lost := ap.DeepCopy()
			lost.Status.AccessPointID, lost.Status.Created = "", false
			Expect(k8sClient.Status().Patch(ctx, lost, client.MergeFrom(&ap))).To(Succeed())
			aws.unlisted = unlisted
			// While the list does not show it, the token is refused: an error and a retry, not a second one.
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
			Expect(err != nil).To(Equal(unlisted > 0))
			serve(name)
			Expect(aws.points).To(HaveLen(before))
			Expect(requests(s)[0].Status.AccessPointID).To(Equal(ap.Status.AccessPointID))
			Expect(requests(s)[0].Status.Created).To(BeTrue())
		}
	})

	It("tags everything it asks for with the share, which the narrowed rights require", func() {
		ns := namespace("a")
		create(ns)
		s := managed("teams/{namespace}")
		create(s)
		readyShare(s)
		create(claim(ns.Name, s.Name+"-rw"))
		Eventually(func() int { return len(requests(s)) }, timeout, interval).Should(Equal(1))
		serve(requests(s)[0].Name)
		Expect(aws.asked).To(HaveLen(1))
		Expect(aws.asked[0].Tags).To(HaveKeyWithValue("sharedfs.io/share-uid", string(s.UID)))
		Expect(aws.asked[0].Name).To(HavePrefix("sharedfs-"))
	})

	It("does not follow a request that says more than the share", func() {
		ns := namespace("a")
		create(ns)
		s := managed("teams/{namespace}")
		create(s)
		readyShare(s)
		forge := func(namespace, path string, access sharedfsv1alpha1.Access) *sharedfsv1alpha1.FilesystemShareAccessPoint {
			ap := &sharedfsv1alpha1.FilesystemShareAccessPoint{
				ObjectMeta: metav1.ObjectMeta{Name: accesspoint.Name(s.UID, path, access)},
				Spec: sharedfsv1alpha1.FilesystemShareAccessPointSpec{
					ShareRef:  sharedfsv1alpha1.ShareReference{Name: s.Name, UID: s.UID},
					Namespace: namespace, Path: path, Access: access,
				},
			}
			// Owned by the share, for a namespace that exists and is granted: only what is forged can
			// be the reason for a refusal.
			Expect(controllerutil.SetOwnerReference(s, ap, k8sClient.Scheme())).To(Succeed())
			create(ap)
			serve(ap.Name)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ap), ap)).To(Succeed())
			return ap
		}
		for _, ap := range []*sharedfsv1alpha1.FilesystemShareAccessPoint{
			forge("", "/", sharedfsv1alpha1.AccessReadWrite),
			forge(ns.Name, "teams", sharedfsv1alpha1.AccessReadWrite),
			forge(ns.Name, "teams/y", sharedfsv1alpha1.AccessReadOnly),
		} {
			Expect(meta.FindStatusCondition(ap.Status.Conditions, sharedfsv1alpha1.ConditionReady)).To(
				haveCondition(metav1.ConditionFalse, sharedfsv1alpha1.ReasonAccessPointRefused))
		}
		Expect(aws.asked).To(BeEmpty())
		// The control: the same request with nothing forged is served.
		good := forge(ns.Name, "teams/"+ns.Name, sharedfsv1alpha1.AccessReadWrite)
		Expect(meta.FindStatusCondition(good.Status.Conditions, sharedfsv1alpha1.ConditionReady)).To(
			haveCondition(metav1.ConditionTrue, sharedfsv1alpha1.ReasonVerified))
	})

	It("makes nothing for a request the core would not have made", func() {
		ns := namespace("") // exists, not granted
		create(ns)
		s := managed("teams/{namespace}")
		create(s)
		readyShare(s)
		for _, name := range []string{ns.Name, "nobody"} {
			path := "teams/" + name
			ap := &sharedfsv1alpha1.FilesystemShareAccessPoint{
				ObjectMeta: metav1.ObjectMeta{Name: accesspoint.Name(s.UID, path, sharedfsv1alpha1.AccessReadWrite)},
				Spec: sharedfsv1alpha1.FilesystemShareAccessPointSpec{
					ShareRef:  sharedfsv1alpha1.ShareReference{Name: s.Name, UID: s.UID},
					Namespace: name, Path: path, Access: sharedfsv1alpha1.AccessReadWrite,
				},
			}
			Expect(controllerutil.SetOwnerReference(s, ap, k8sClient.Scheme())).To(Succeed())
			create(ap)
			serve(ap.Name)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ap), ap)).To(Succeed())
			Expect(meta.FindStatusCondition(ap.Status.Conditions, sharedfsv1alpha1.ConditionReady)).To(
				haveCondition(metav1.ConditionFalse, sharedfsv1alpha1.ReasonAccessPointRefused), name)
		}
		Expect(aws.asked).To(BeEmpty())
	})

	It("finds again what it made and did not record, and hands out nothing that is going", func() {
		ns := namespace("a")
		create(ns)
		s := managed("scratch/again")
		create(s)
		readyShare(s)
		first := claim(ns.Name, s.Name+"-rw")
		create(first)
		Eventually(func() int { return len(requests(s)) }, timeout, interval).Should(Equal(1))
		ap := requests(s)[0]
		serve(ap.Name)
		provisioned(first)
		// The record is lost after the access point was made.
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&ap), &ap)).To(Succeed())
		id := ap.Status.AccessPointID
		ap.Status = sharedfsv1alpha1.FilesystemShareAccessPointStatus{}
		Expect(k8sClient.Status().Update(ctx, &ap)).To(Succeed())
		serve(ap.Name)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&ap), &ap)).To(Succeed())
		Expect(ap.Status.AccessPointID).To(Equal(id))
		Expect(aws.points).To(HaveLen(1))

		Expect(k8sClient.Delete(ctx, &ap)).To(Succeed())
		second := claim(ns.Name, s.Name+"-rw")
		create(second)
		neverProvisioned(second)
		// Removed in AWS by hand: nothing is left to wait for.
		Expect(aws.Delete(ctx, id)).To(Succeed())
		gone := ap.UID
		serve(ap.Name)
		// The claim that waits may already have asked again, under the same name.
		var now sharedfsv1alpha1.FilesystemShareAccessPoint
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&ap), &now); !apierrors.IsNotFound(err) {
			Expect(err).NotTo(HaveOccurred())
			Expect(now.UID).NotTo(Equal(gone))
		}
	})

	It("does not take as its own an access point of the right name that is not what it would make", func() {
		ns := namespace("a")
		create(ns)
		s := managed("scratch/named")
		create(s)
		readyShare(s)
		create(claim(ns.Name, s.Name+"-rw"))
		Eventually(func() int { return len(requests(s)) }, timeout, interval).Should(Equal(1))
		ap := requests(s)[0]
		for _, wrong := range []accesspoint.Info{
			{FileSystemID: fs, Root: "/elsewhere", User: &accesspoint.User{UID: 1000, GID: 1000}},
			{FileSystemID: fs, Root: "/scratch/named", User: &accesspoint.User{UID: 2000, GID: 2000}},
		} {
			wrong.ID, wrong.Available = hexID("fsap-"), true
			aws.points[wrong.ID], aws.tokens[string(ap.UID)] = wrong, wrong.ID
			serve(ap.Name)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&ap), &ap)).To(Succeed())
			Expect(ap.Status.Created).To(BeFalse())
			Expect(meta.FindStatusCondition(ap.Status.Conditions, sharedfsv1alpha1.ConditionReady)).To(
				haveCondition(metav1.ConditionFalse, sharedfsv1alpha1.ReasonAccessPointMismatch))
		}
		// Nor deleted with the request; nor is one the record does not call the controller's.
		ap.Status.AccessPointID = aws.tokens[string(ap.UID)]
		Expect(k8sClient.Status().Update(ctx, &ap)).To(Succeed())
		Expect(k8sClient.Delete(ctx, &ap)).To(Succeed())
		serve(ap.Name)
		Expect(aws.deleted).To(BeEmpty())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(&ap), &ap))).To(BeTrue())
		Expect(aws.asked).To(BeEmpty())
	})

	It("acts only on the file systems it was told about", func() {
		ns := namespace("a")
		create(ns)
		s := managed("teams/{namespace}")
		create(s)
		readyShare(s)
		pvc := claim(ns.Name, s.Name+"-rw")
		create(pvc)
		Eventually(func() int { return len(requests(s)) }, timeout, interval).Should(Equal(1))
		r.FileSystems = []string{hexID("fs-")}
		serve(requests(s)[0].Name)
		Expect(aws.asked).To(BeEmpty())
		neverProvisioned(pvc)
	})

	It("says an access point an admin named is not what the share says, and stops the share", func() {
		ap := hexID("fsap-")
		aws.points[ap] = accesspoint.Info{ID: ap, FileSystemID: fs, Root: "/elsewhere", User: &accesspoint.User{UID: 7, GID: 7}, Available: true}
		s := s3Share(fs, ap, "", "datasets", grant("a", sharedfsv1alpha1.AccessReadOnly))
		create(s)
		readyShare(s)
		Eventually(func() int { return len(requests(s)) }, timeout, interval).Should(Equal(1))
		serve(requests(s)[0].Name)
		Eventually(readyOf(s), timeout, interval).Should(haveCondition(metav1.ConditionFalse, sharedfsv1alpha1.ReasonAccessPointMismatch))

		// An error that comes after says nothing for the access point: the share stays stopped.
		aws.fail = errors.New("throttled")
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: requests(s)[0].Name}})
		Expect(err).To(HaveOccurred())
		aws.fail = nil
		var request sharedfsv1alpha1.FilesystemShareAccessPoint
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: requests(s)[0].Name}, &request)).To(Succeed())
		Expect(meta.FindStatusCondition(request.Status.Conditions, sharedfsv1alpha1.ConditionReady)).To(
			haveCondition(metav1.ConditionFalse, sharedfsv1alpha1.ReasonAccessPointMismatch))

		// Root, or no user at all, is as wrong as another root directory.
		for _, user := range []*accesspoint.User{nil, {UID: 0, GID: 0}} {
			aws.points[ap] = accesspoint.Info{ID: ap, FileSystemID: fs, Root: "/datasets", User: user, Available: true}
			serve(requests(s)[0].Name)
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: requests(s)[0].Name}, &request)).To(Succeed())
			Expect(meta.FindStatusCondition(request.Status.Conditions, sharedfsv1alpha1.ConditionReady)).To(
				haveCondition(metav1.ConditionFalse, sharedfsv1alpha1.ReasonAccessPointMismatch))
		}

		// Put right in AWS, it is checked, and the share says so.
		aws.points[ap] = accesspoint.Info{ID: ap, FileSystemID: fs, Root: "/datasets", User: &accesspoint.User{UID: 7, GID: 7}, Available: true}
		serve(requests(s)[0].Name)
		Eventually(func(g Gomega) *metav1.Condition {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(s), s)).To(Succeed())
			return meta.FindStatusCondition(s.Status.Conditions, sharedfsv1alpha1.ConditionAccessPointVerified)
		}, timeout, interval).Should(haveCondition(metav1.ConditionTrue, sharedfsv1alpha1.ReasonVerified))
		Expect(aws.asked).To(BeEmpty())
		Expect(aws.deleted).To(BeEmpty())
	})

	It("deletes only what it made, and only once no volume names it", func() {
		ns := namespace("a")
		create(ns)
		s := managed("scratch/shared")
		create(s)
		readyShare(s)
		pvc := claim(ns.Name, s.Name+"-rw")
		create(pvc)
		Eventually(func() int { return len(requests(s)) }, timeout, interval).Should(Equal(1))
		request := requests(s)[0]
		serve(request.Name)
		pv := provisioned(pvc)

		Expect(k8sClient.Delete(ctx, &request)).To(Succeed())
		serve(request.Name)
		Expect(aws.deleted).To(BeEmpty())
		Expect(k8sClient.Delete(ctx, pvc)).To(Succeed())
		gone(pvc)
		Expect(k8sClient.Delete(ctx, pv)).To(Succeed())
		gone(pv)
		serve(request.Name)
		Expect(aws.deleted).To(HaveLen(1))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(&request), &request))).To(BeTrue())
	})
})
