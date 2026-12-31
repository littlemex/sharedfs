package controller

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sharedfsv1alpha1 "github.com/littlemex/sharedfs/api/v1alpha1"
	"github.com/littlemex/sharedfs/internal/metrics"
	"github.com/littlemex/sharedfs/internal/sharepath"
	"github.com/littlemex/sharedfs/internal/volume"
)

// ShareReconciler checks that a FilesystemShare is safe to provision from, owns its two
// StorageClasses, and keeps the share, through its finalizer, until no volume provisioned from it
// remains. Of the share it writes only the status and the finalizer.
type ShareReconciler struct {
	client.Client
	APIReader client.Reader
}

// +kubebuilder:rbac:groups=sharedfs.io,resources=filesystemshares,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=sharedfs.io,resources=filesystemshares/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sharedfs.io,resources=filesystemshares/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=storage.k8s.io,resources=csidrivers,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

func (r *ShareReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var share sharedfsv1alpha1.FilesystemShare
	if err := r.Get(ctx, req.NamespacedName, &share); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !share.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalize(ctx, &share)
	}
	if !controllerutil.ContainsFinalizer(&share, sharedfsv1alpha1.Finalizer) {
		patch := client.MergeFrom(share.DeepCopy())
		controllerutil.AddFinalizer(&share, sharedfsv1alpha1.Finalizer)
		if err := r.Patch(ctx, &share, patch); err != nil {
			return ctrl.Result{}, err
		}
	}
	before := share.DeepCopy()
	share.Status.ObservedGeneration = share.Generation

	volumes, err := r.volumes(ctx, r.Client, &share)
	if err != nil {
		return ctrl.Result{}, err
	}
	share.Status.Volumes = int32(len(volumes))
	switch rw := grantsReadWrite(&share); {
	case rw && share.Status.ReadWriteSince == nil:
		share.Status.ReadWriteSince = &metav1.Time{Time: time.Now().Truncate(time.Second)}
	case !rw:
		share.Status.ReadWriteSince = nil
	}

	reason, msg, err := r.check(ctx, &share)
	if err != nil {
		return ctrl.Result{}, err
	}
	verified := false
	if s := share.Spec.Source; s != nil && s.S3Files != nil && reason == sharedfsv1alpha1.ReasonResolved {
		var mismatch string
		if s.S3Files.AccessPoints != (sharedfsv1alpha1.AccessPoints{}) {
			if mismatch, verified, err = checkSuppliedAccessPoints(ctx, r.Client, &share); err != nil {
				return ctrl.Result{}, err
			}
		}
		if mismatch != "" {
			reason, msg = sharedfsv1alpha1.ReasonAccessPointMismatch, mismatch
			if n := share.Status.Volumes; n > 0 {
				// Nothing takes a mounted directory back.
				msg += fmt.Sprintf("; %d volume(s) already made may mount it: delete their claims", n)
			}
		}
	}
	// The classes exist whatever the verdict, so a claim of a share that is not Ready is told
	// why (ShareNotReady) instead of waiting on a StorageClass that does not exist.
	if taken, err := r.ensureClasses(ctx, &share); err != nil {
		return ctrl.Result{}, err
	} else if taken != "" && reason == sharedfsv1alpha1.ReasonResolved {
		reason, msg = sharedfsv1alpha1.ReasonStorageClassTaken,
			fmt.Sprintf("StorageClass %s exists and is not this share's; rename the share or remove that class", taken)
	}
	setCondition(&share.Status.Conditions, share.Generation, sharedfsv1alpha1.ConditionReady,
		reason == sharedfsv1alpha1.ReasonResolved, reason, msg)
	if s := share.Spec.Source; s != nil && s.S3Files != nil && s.S3Files.AccessPoints != (sharedfsv1alpha1.AccessPoints{}) {
		if verified {
			setCondition(&share.Status.Conditions, share.Generation, sharedfsv1alpha1.ConditionAccessPointVerified, true,
				sharedfsv1alpha1.ReasonVerified, "the access-point controller found the access points as this share says")
		} else {
			setCondition(&share.Status.Conditions, share.Generation, sharedfsv1alpha1.ConditionAccessPointVerified, false,
				sharedfsv1alpha1.ReasonUnverified, "the access points' file system and root are as the admin states them; overlap is judged by spec.path")
		}
	}
	metrics.SetShareReady(share.Name, strconv.FormatBool(reason == sharedfsv1alpha1.ReasonResolved), reason)
	return ctrl.Result{}, r.updateStatus(ctx, &share, before)
}

// check runs every safety check in order and returns the first failing reason, or Resolved with
// any warnings in the message. Transient read errors are returned to be retried.
//
//nolint:gocyclo // one refusal after another, in order
func (r *ShareReconciler) check(ctx context.Context, share *sharedfsv1alpha1.FilesystemShare) (string, string, error) {
	path, err := sharepath.Parse(share.Spec.Path)
	if err != nil {
		return sharedfsv1alpha1.ReasonInvalidPath, err.Error(), nil
	}
	if err := validateGrants(share); err != nil {
		return sharedfsv1alpha1.ReasonInvalidGrant, err.Error(), nil
	}
	src, bad, err := shareSource(ctx, r.Client, share)
	if err != nil {
		return "", "", err
	}
	if bad != nil {
		return bad.Reason, bad.Message, nil
	}
	records, err := r.records(ctx, share)
	if err != nil {
		return "", "", err
	}
	if prev := share.Status.Resolved; prev != nil && (share.Status.Volumes > 0 || records > 0) {
		// Volumes made from the old source keep mounting it; new ones would mount another file
		// system under the same share and directory records.
		old, _ := volume.Recorded(prev)
		ofs, obase := old.Identity()
		nfs, nbase := src.Identity()
		if ofs != nfs || obase != nbase {
			return sharedfsv1alpha1.ReasonSourceChanged, fmt.Sprintf(
				"PersistentVolume %s now points at another file system than the %d volume(s) and %d directory record(s) of this share; restore it, or create a new share", share.Spec.PersistentVolumeRef.Name, share.Status.Volumes, records), nil
		}
	}
	share.Status.Resolved = src.Status()
	if !path.IsRoot() && !src.Backend.Capabilities().SubDirectories {
		return sharedfsv1alpha1.ReasonSubPathUnsupported,
			fmt.Sprintf("driver %s cannot mount a directory below the root; use path \"/\"", src.Backend.Driver()), nil
	}
	if caps := src.Backend.Capabilities(); (path.PerNamespace() && !caps.PerNamespace) || (share.Spec.Provision != nil && !caps.Provision) {
		return sharedfsv1alpha1.ReasonSubPathUnsupported,
			fmt.Sprintf("%s shares take a fixed path and provision nothing", src.Backend.Driver()), nil
	}
	if !src.Reserved {
		return sharedfsv1alpha1.ReasonSourceUnreserved, fmt.Sprintf(
			"PersistentVolume %s is neither bound nor reserved with claimRef, so any namespace could bind it directly and skip the grants; reserve it", share.Spec.PersistentVolumeRef.Name), nil
	}
	if !src.Bound && src.ReservedFor != "" {
		// Reserved by name only: whoever creates that namespace and a claim of that name takes
		// the whole file system.
		var ns corev1.Namespace
		if err := r.Get(ctx, types.NamespacedName{Name: src.ReservedFor}, &ns); apierrors.IsNotFound(err) {
			return sharedfsv1alpha1.ReasonSourceUnreserved, fmt.Sprintf(
				"PersistentVolume %s is reserved for namespace %s, which does not exist: create it as an admin namespace, or bind the volume", share.Spec.PersistentVolumeRef.Name, src.ReservedFor), nil
		} else if err != nil {
			return "", "", err
		}
	}
	if reason, msg, err := r.checkDriver(ctx, src.Backend.Driver()); err != nil || reason != "" {
		return reason, msg, err
	}
	var warnings []string
	if w := missingAccessPoint(share, src); w != "" {
		warnings = append(warnings, w)
	}
	if overlap, warn, err := r.checkOverlap(ctx, share, src); err != nil {
		return "", "", err
	} else if overlap != "" {
		return sharedfsv1alpha1.ReasonOverlappingShare, overlap, nil
	} else if warn != "" {
		warnings = append(warnings, warn)
	}
	if src.ReservedFor != "" {
		var ns corev1.Namespace
		if err := r.Get(ctx, types.NamespacedName{Name: src.ReservedFor}, &ns); err == nil {
			if ok, _ := grantFor(share, &ns, sharedfsv1alpha1.AccessReadOnly); ok {
				warnings = append(warnings, fmt.Sprintf(
					"the source is bound or reserved to namespace %s, which this share also grants: that namespace can mount the whole file system", ns.Name))
			}
		}
	}
	if w, err := r.quotaWarning(ctx, share, src); err != nil {
		return "", "", err
	} else if w != "" {
		warnings = append(warnings, w)
	}
	var msg strings.Builder
	fmt.Fprintf(&msg, "%s on %s, path %s", src.VolumeHandle, src.Backend.Driver(), share.Spec.Path)
	for _, w := range warnings {
		msg.WriteString("; warning: " + w)
	}
	return sharedfsv1alpha1.ReasonResolved, msg.String(), nil
}

// records counts the share's directory records.
func (r *ShareReconciler) records(ctx context.Context, share *sharedfsv1alpha1.FilesystemShare) (int, error) {
	var list sharedfsv1alpha1.FilesystemShareDirectoryList
	if err := r.List(ctx, &list, client.MatchingFields{indexDirShare: string(share.UID)}); err != nil {
		return 0, err
	}
	return len(list.Items), nil
}

// quotaWarning names the namespaces a share with a quota grants ReadWrite that do not enforce Pod
// Security restricted: a root process there can move files to another project, out of the
// quota or into another team's (measured), unless root squash is on.
func (r *ShareReconciler) quotaWarning(ctx context.Context, share *sharedfsv1alpha1.FilesystemShare, src *volume.Source) (string, error) {
	if !grantsReadWrite(share) {
		metrics.QuotaUnrestricted.WithLabelValues(share.Name).Set(0)
		return "", nil
	}
	fs, _ := src.Identity()
	if quoted, err := quotaOnFilesystem(ctx, r.Client, fs); err != nil || !quoted {
		metrics.QuotaUnrestricted.WithLabelValues(share.Name).Set(0)
		return "", err
	}
	var list corev1.NamespaceList
	if err := r.List(ctx, &list); err != nil {
		return "", err
	}
	var names []string
	defer func() { metrics.QuotaUnrestricted.WithLabelValues(share.Name).Set(float64(len(names))) }()
	for i := range list.Items {
		ns := &list.Items[i]
		if ok, _ := grantFor(share, ns, sharedfsv1alpha1.AccessReadWrite); ok && ns.Labels[podSecurityEnforce] != podSecurityRestricted {
			names = append(names, ns.Name)
		}
	}
	if len(names) == 0 {
		return "", nil
	}
	shown := names
	if len(shown) > 5 {
		shown = append(append([]string{}, shown[:5]...), "...")
	}
	return fmt.Sprintf("this file system has quotas and namespaces %s are not Pod Security restricted: unless root squash is on, a root pod there can move files into or out of any quota",
		strings.Join(shown, ", ")), nil
}

// missingAccessPoint names a granted access that the source cannot be mounted with.
func missingAccessPoint(share *sharedfsv1alpha1.FilesystemShare, src *volume.Source) string {
	for _, g := range share.Spec.Grants {
		if !src.Backend.Has(src.VolumeAttributes, g.Access) {
			return fmt.Sprintf("a grant allows %s, which has no access point: such claims stay Pending", g.Access)
		}
	}
	return ""
}

// checkDriver refuses drivers whose CSIDriver object would undo the guarantees: a "File"
// fsGroupPolicy lets kubelet chown the shared tree recursively for any pod's fsGroup, and the
// Ephemeral lifecycle lets pods mount the file system inline without any PersistentVolume.
func (r *ShareReconciler) checkDriver(ctx context.Context, name string) (string, string, error) {
	var d storagev1.CSIDriver
	if err := r.Get(ctx, types.NamespacedName{Name: name}, &d); err != nil {
		if apierrors.IsNotFound(err) {
			return sharedfsv1alpha1.ReasonDriverNotInstalled, fmt.Sprintf("CSIDriver %s is not installed", name), nil
		}
		return "", "", err
	}
	if p := d.Spec.FSGroupPolicy; p != nil && *p == storagev1.FileFSGroupPolicy {
		return sharedfsv1alpha1.ReasonUnsafeDriverPolicy,
			fmt.Sprintf("CSIDriver %s has fsGroupPolicy File: kubelet would chown the shared directory for every pod's fsGroup", name), nil
	}
	if slices.Contains(d.Spec.VolumeLifecycleModes, storagev1.VolumeLifecycleEphemeral) {
		return sharedfsv1alpha1.ReasonUnsafeDriverPolicy,
			fmt.Sprintf("CSIDriver %s allows inline ephemeral volumes: pods could mount the file system without a grant", name), nil
	}
	return "", "", nil
}

// checkOverlap compares the share with every other share on the same file system. When one
// share's directory may lie strictly inside the other's and the outer share grants ReadWrite, a
// writer of the outer path can rename or plant files in what the inner one exposes. One share of
// such a pair is not Ready: the one that brought the conflict later (see gives). A read-only outer
// share, and two shares that may name the same directory, only warn. A share being deleted counts
// while it still has volumes.
func (r *ShareReconciler) checkOverlap(ctx context.Context, share *sharedfsv1alpha1.FilesystemShare, src *volume.Source) (string, string, error) {
	var list sharedfsv1alpha1.FilesystemShareList
	if err := r.List(ctx, &list); err != nil {
		return "", "", err
	}
	fs, base := src.Identity()
	self, err := fullPath(base, share.Spec.Path)
	if err != nil {
		// Fail closed: a path that cannot be compared is not provisioned from.
		return fmt.Sprintf("cannot compare path %s with other shares: %v", share.Spec.Path, err), "", nil
	}
	var warnings []string
	for i := range list.Items {
		other := &list.Items[i]
		if other.UID == share.UID || (!other.DeletionTimestamp.IsZero() && other.Status.Volumes == 0) {
			continue
		}
		osrc, err := r.sourceOf(ctx, other)
		if err != nil {
			return "", "", err
		}
		if osrc == nil {
			continue
		}
		// Before the file systems are compared: a share that names the wrong file system for an
		// access point is found too.
		if why := accessPointConflict(share, other); why != "" {
			if createdAfter(share, other) {
				return why, "", nil
			}
			continue // the other one, created later, gives way
		}
		ofs, obase := osrc.Identity()
		if ofs != fs {
			continue
		}
		them, err := fullPath(obase, other.Spec.Path)
		if err != nil {
			continue
		}
		otherHolds, shareHolds := sharepath.MayContain(them, self), sharepath.MayContain(self, them)
		var outer, inner *sharedfsv1alpha1.FilesystemShare
		switch {
		case otherHolds && shareHolds:
			if self.String() != them.String() {
				warnings = append(warnings, fmt.Sprintf("share %s (path %s) may name the same directory for some namespace", other.Name, other.Spec.Path))
			}
			continue
		case otherHolds:
			outer, inner = other, share
		case shareHolds:
			outer, inner = share, other
		default:
			continue
		}
		if outer.Annotations[sharedfsv1alpha1.AnnotationAllowOverlap] == annotationOn {
			continue
		}
		if !grantsReadWrite(outer) {
			warnings = append(warnings, fmt.Sprintf("readers of share %s (path %s) can read what share %s (path %s) exposes",
				outer.Name, outer.Spec.Path, inner.Name, inner.Spec.Path))
			continue
		}
		if gives(share, outer, inner) {
			return fmt.Sprintf("share %s (path %s) grants ReadWrite on a directory that may contain share %s (path %s): "+
				"a writer of the outer path can replace the inner directory. Annotate %s with %s=true if that is intended",
				outer.Name, outer.Spec.Path, inner.Name, inner.Spec.Path, outer.Name, sharedfsv1alpha1.AnnotationAllowOverlap), "", nil
		}
	}
	return "", strings.Join(warnings, "; "), nil
}

// accessPointConflict says why two shares may not name their access points as they do, or "".
// An access point has one file system and one root, so shares naming it must say the same of
// both (overlap is judged by what they say); and one that is one share's read-only access point
// must not be another's read-write one.
func accessPointConflict(share, other *sharedfsv1alpha1.FilesystemShare) string {
	if share.Spec.Source == nil || other.Spec.Source == nil || share.Spec.Source.S3Files == nil || other.Spec.Source.S3Files == nil {
		return ""
	}
	x, y := share.Spec.Source.S3Files, other.Spec.Source.S3Files
	for _, id := range []string{x.AccessPoints.ReadWrite, x.AccessPoints.ReadOnly} {
		if id == "" || (id != y.AccessPoints.ReadWrite && id != y.AccessPoints.ReadOnly) {
			continue
		}
		switch {
		case x.FileSystemID != y.FileSystemID || share.Spec.Path != other.Spec.Path:
			return fmt.Sprintf("access point %s is also named by share %s, with file system %s and path %s; an access point has one of each",
				id, other.Name, y.FileSystemID, other.Spec.Path)
		case (id == x.AccessPoints.ReadWrite) != (id == y.AccessPoints.ReadWrite):
			return fmt.Sprintf("access point %s is read-only in one of this share and share %s, and read-write in the other", id, other.Name)
		}
	}
	return ""
}

// createdAfter orders two shares: by creation, then by UID, so both reach the same verdict.
func createdAfter(a, b *sharedfsv1alpha1.FilesystemShare) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return b.CreationTimestamp.Before(&a.CreationTimestamp)
	}
	return a.UID > b.UID
}

// sourceOf resolves another share's source, or nil if it has none that resolves.
func (r *ShareReconciler) sourceOf(ctx context.Context, share *sharedfsv1alpha1.FilesystemShare) (*volume.Source, error) {
	if src, _, err := shareSource(ctx, r.Client, share); err != nil || src != nil {
		return src, err
	}
	// The source is gone or changed, but volumes made from it may remain: compare what they mount.
	if res := share.Status.Resolved; res != nil && share.Status.Volumes > 0 {
		if src, ok := volume.Recorded(res); ok {
			return src, nil
		}
	}
	return nil, nil
}

// gives reports whether a gives way to b in a conflicting pair where outer may contain inner.
// The share that brought the conflict later gives way: the outer one by the time it first
// granted ReadWrite (not yet recorded counts as later than anything), the inner one by its creation; then the
// greater UID. A share in use therefore keeps its place against a ReadWrite grant added later to
// an outer share, and both shares reach the same verdict.
func gives(a, outer, inner *sharedfsv1alpha1.FilesystemShare) bool {
	since := func(s *sharedfsv1alpha1.FilesystemShare) time.Time {
		if s == outer {
			if s.Status.ReadWriteSince == nil {
				return time.Now().Add(time.Hour)
			}
			return s.Status.ReadWriteSince.Time
		}
		return s.CreationTimestamp.Time
	}
	to, ti := since(outer), since(inner)
	var later *sharedfsv1alpha1.FilesystemShare
	switch {
	case to.After(ti):
		later = outer
	case ti.After(to):
		later = inner
	case outer.UID > inner.UID:
		later = outer
	default:
		later = inner
	}
	return later == a
}

// fullPath is a share's path from the file system root: the source's own sub-path base (for
// Lustre the mountname, which may itself name a directory) joined with the share's path.
func fullPath(base, path string) (sharepath.Template, error) {
	if base == "" {
		return sharepath.Parse(path)
	}
	return sharepath.Parse(sharepath.Join(base, path))
}

func isReady(s *sharedfsv1alpha1.FilesystemShare) bool {
	return meta.IsStatusConditionTrue(s.Status.Conditions, sharedfsv1alpha1.ConditionReady)
}

// ensureClasses creates the share's two StorageClasses. Expansion is disallowed: the API server
// then refuses to resize a claim, so a resize never reaches the driver with a handle that is not
// a file system. It returns the name of a class that exists but is not the share's.
func (r *ShareReconciler) ensureClasses(ctx context.Context, share *sharedfsv1alpha1.FilesystemShare) (taken string, err error) {
	names := ClassNames(share)
	share.Status.StorageClasses = &names
	for _, c := range []struct {
		name   string
		access sharedfsv1alpha1.Access
	}{{names.ReadWrite, sharedfsv1alpha1.AccessReadWrite}, {names.ReadOnly, sharedfsv1alpha1.AccessReadOnly}} {
		var existing storagev1.StorageClass
		err = r.Get(ctx, types.NamespacedName{Name: c.name}, &existing)
		if err == nil {
			if !metav1.IsControlledBy(&existing, share) && taken == "" {
				taken = c.name
			}
			continue
		}
		if !apierrors.IsNotFound(err) {
			return "", err
		}
		reclaim := corev1.PersistentVolumeReclaimDelete
		immediate := storagev1.VolumeBindingImmediate
		sc := &storagev1.StorageClass{
			ObjectMeta: metav1.ObjectMeta{
				Name:   c.name,
				Labels: map[string]string{sharedfsv1alpha1.LabelShareUID: string(share.UID)},
			},
			Provisioner:          sharedfsv1alpha1.ProvisionerName,
			ReclaimPolicy:        &reclaim,
			AllowVolumeExpansion: new(bool),
			VolumeBindingMode:    &immediate,
			Parameters: map[string]string{
				sharedfsv1alpha1.ParameterShare:    share.Name,
				sharedfsv1alpha1.ParameterShareUID: string(share.UID),
				sharedfsv1alpha1.ParameterAccess:   string(c.access),
			},
		}
		if err := controllerutil.SetControllerReference(share, sc, r.Scheme()); err != nil {
			return "", err
		}
		if err := r.Create(ctx, sc); err != nil && !apierrors.IsAlreadyExists(err) {
			return "", err
		}
	}
	return taken, nil
}

// finalize keeps the share while any volume provisioned from it remains (read live: a volume
// created a moment ago may not be cached).
func (r *ShareReconciler) finalize(ctx context.Context, share *sharedfsv1alpha1.FilesystemShare) error {
	if !controllerutil.ContainsFinalizer(share, sharedfsv1alpha1.Finalizer) {
		return nil
	}
	volumes, err := r.volumes(ctx, r.APIReader, share)
	if err != nil {
		return err
	}
	if len(volumes) > 0 {
		before := share.DeepCopy()
		share.Status.Volumes = int32(len(volumes))
		claims := make([]string, 0, 5)
		for i := range volumes {
			if len(claims) == 5 {
				claims = append(claims, "...")
				break
			}
			if ref := volumes[i].Spec.ClaimRef; ref != nil {
				claims = append(claims, ref.Namespace+"/"+ref.Name)
			}
		}
		setCondition(&share.Status.Conditions, share.Generation, sharedfsv1alpha1.ConditionReady, false,
			sharedfsv1alpha1.ReasonVolumesRemaining, fmt.Sprintf(
				"waiting for %d provisioned PersistentVolume(s) to go; delete the claims (%s) or remove their grants",
				len(volumes), strings.Join(claims, ", ")))
		return client.IgnoreNotFound(r.updateStatus(ctx, share, before))
	}
	metrics.ForgetShare(share.Name)
	patch := client.MergeFrom(share.DeepCopy())
	controllerutil.RemoveFinalizer(share, sharedfsv1alpha1.Finalizer)
	return client.IgnoreNotFound(r.Patch(ctx, share, patch))
}

func (r *ShareReconciler) volumes(ctx context.Context, reader client.Reader, share *sharedfsv1alpha1.FilesystemShare) ([]corev1.PersistentVolume, error) {
	var pvs corev1.PersistentVolumeList
	if err := reader.List(ctx, &pvs, client.MatchingLabels{sharedfsv1alpha1.LabelShareUID: string(share.UID)}); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(pvs.Items, func(pv corev1.PersistentVolume) bool { return volume.IsInternal(&pv) }), nil
}

func (r *ShareReconciler) updateStatus(ctx context.Context, share, before *sharedfsv1alpha1.FilesystemShare) error {
	if equality.Semantic.DeepEqual(&before.Status, &share.Status) {
		return nil
	}
	return r.Status().Patch(ctx, share, client.MergeFrom(before))
}

// SetupWithManager sets up the controller with the Manager.
func (r *ShareReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&sharedfsv1alpha1.FilesystemShare{}).
		Owns(&storagev1.StorageClass{}).
		Watches(&corev1.PersistentVolume{}, handler.EnqueueRequestsFromMapFunc(r.sharesForPV)).
		Watches(&storagev1.CSIDriver{}, handler.EnqueueRequestsFromMapFunc(r.allShares)).
		// Namespace labels decide grants, and Pod Security labels the quota warning.
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.allShares),
			builder.WithPredicates(predicate.LabelChangedPredicate{})).
		// A share's change can change another share's overlap verdict.
		Watches(&sharedfsv1alpha1.FilesystemShare{}, handler.EnqueueRequestsFromMapFunc(r.allShares),
			builder.WithPredicates(shareChanged)).
		Owns(&sharedfsv1alpha1.FilesystemShareAccessPoint{}, builder.MatchEveryOwner, builder.WithPredicates(accessPointChanged)).
		Named("filesystemshare").
		Complete(r)
}

func (r *ShareReconciler) sharesForPV(ctx context.Context, o client.Object) []reconcile.Request {
	if name := o.GetAnnotations()[sharedfsv1alpha1.AnnotationShareName]; name != "" {
		return toRequests([]types.NamespacedName{{Name: name}})
	}
	var list sharedfsv1alpha1.FilesystemShareList
	if err := r.List(ctx, &list, client.MatchingFields{indexShareSource: o.GetName()}); err != nil {
		logf.FromContext(ctx).Error(err, "listing shares of a source", "pv", o.GetName())
		return nil
	}
	keys := make([]types.NamespacedName, 0, len(list.Items))
	for _, s := range list.Items {
		keys = append(keys, types.NamespacedName{Name: s.Name})
	}
	return toRequests(keys)
}

func (r *ShareReconciler) allShares(ctx context.Context, _ client.Object) []reconcile.Request {
	var list sharedfsv1alpha1.FilesystemShareList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	keys := make([]types.NamespacedName, 0, len(list.Items))
	for _, s := range list.Items {
		keys = append(keys, types.NamespacedName{Name: s.Name})
	}
	return toRequests(keys)
}
