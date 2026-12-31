package accesspoint

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sharedfsv1alpha1 "github.com/littlemex/sharedfs/api/v1alpha1"
	"github.com/littlemex/sharedfs/internal/sharepath"
)

const (
	// recheck is how often a ready access point is looked at again.
	recheck = 10 * time.Minute
	soon    = 5 * time.Second
	// settling is how long after a request was made an access point may still be unknown to AWS.
	settling = 2 * time.Minute
)

// Reconciler serves FilesystemShareAccessPoints.
type Reconciler struct {
	client.Client
	// Live reads past the cache, where acting on a stale view would delete what is in use.
	Live client.Reader
	AWS  API
	// FileSystems are the only file systems it acts on.
	FileSystems []string
	// Drain is the wait between taking a request out of use and looking for the volumes that name it.
	Drain time.Duration
}

// Its rights are in config/access-points, apart from the core's: generated markers would add them to
// the core's role.

// Reconcile makes or checks the access point of one request.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var ap sharedfsv1alpha1.FilesystemShareAccessPoint
	if err := r.Get(ctx, req.NamespacedName, &ap); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !ap.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &ap)
	}
	var share sharedfsv1alpha1.FilesystemShare
	err := r.Get(ctx, types.NamespacedName{Name: ap.Spec.ShareRef.Name}, &share)
	if apierrors.IsNotFound(err) || (err == nil && share.UID != ap.Spec.ShareRef.UID) {
		// Not seen yet, perhaps, or gone: the share's events bring the request back, and garbage
		// collection takes one whose share is gone.
		return ctrl.Result{RequeueAfter: recheck}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	want, supplied, err := r.wanted(&ap, &share)
	if err != nil {
		return ctrl.Result{RequeueAfter: recheck}, r.report(ctx, &ap, sharedfsv1alpha1.ReasonAccessPointRefused, err.Error())
	}
	id := supplied
	if id == "" {
		id = ap.Status.AccessPointID
	}
	if id == "" {
		why, err := r.mayMake(ctx, &ap, &share)
		if err != nil {
			return ctrl.Result{}, err
		}
		if why != "" {
			return ctrl.Result{RequeueAfter: recheck}, r.report(ctx, &ap, sharedfsv1alpha1.ReasonAccessPointRefused, why)
		}
		if id, err = r.create(ctx, &ap, want); err != nil {
			if errors.Is(err, errNotOurs) {
				return ctrl.Result{RequeueAfter: recheck}, nil // reported
			}
			return ctrl.Result{}, err
		}
	}
	got, err := r.AWS.Describe(ctx, id)
	if errors.Is(err, ErrNotFound) {
		if supplied == "" && time.Since(ap.CreationTimestamp.Time) < settling {
			return ctrl.Result{RequeueAfter: soon}, r.report(ctx, &ap, sharedfsv1alpha1.ReasonAccessPointPending, id+" is not known yet")
		}
		return ctrl.Result{RequeueAfter: recheck}, r.report(ctx, &ap, sharedfsv1alpha1.ReasonAccessPointMismatch,
			fmt.Sprintf("access point %s does not exist", id))
	}
	if err != nil {
		if rerr := r.report(ctx, &ap, sharedfsv1alpha1.ReasonAccessPointFailed, reason(err)); rerr != nil {
			return ctrl.Result{}, rerr
		}
		return ctrl.Result{}, err
	}
	if why := differs(want, got, supplied != ""); why != "" {
		return ctrl.Result{RequeueAfter: recheck}, r.report(ctx, &ap, sharedfsv1alpha1.ReasonAccessPointMismatch,
			fmt.Sprintf("access point %s %s", id, why))
	}
	if got.Failed {
		return ctrl.Result{RequeueAfter: recheck}, r.report(ctx, &ap, sharedfsv1alpha1.ReasonAccessPointFailed, id+" failed or is being deleted")
	}
	if !got.Available {
		return ctrl.Result{RequeueAfter: soon}, r.report(ctx, &ap, sharedfsv1alpha1.ReasonAccessPointPending, id+" is not available yet")
	}
	before := ap.DeepCopy()
	ap.Status.AccessPointID, ap.Status.FileSystemID, ap.Status.RootDirectory = id, got.FileSystemID, got.Root
	ready(&ap, true, sharedfsv1alpha1.ReasonVerified, "file system, root and user are as the share says")
	return ctrl.Result{RequeueAfter: recheck}, r.patchStatus(ctx, &ap, before)
}

// mayMake says why nothing is to be made for a request, or "". The core makes requests owned by
// their share, for a namespace that exists and that the share grants; anything else would only
// use up the file system's access points.
func (r *Reconciler) mayMake(ctx context.Context, ap *sharedfsv1alpha1.FilesystemShareAccessPoint, share *sharedfsv1alpha1.FilesystemShare) (string, error) {
	if !slices.ContainsFunc(ap.OwnerReferences, func(o metav1.OwnerReference) bool { return o.UID == share.UID }) {
		return "the request is not owned by its share", nil
	}
	if ap.Spec.Namespace == "" {
		return "", nil
	}
	var ns corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: ap.Spec.Namespace}, &ns); apierrors.IsNotFound(err) {
		return "namespace " + ap.Spec.Namespace + " does not exist", nil
	} else if err != nil {
		return "", err
	}
	for _, g := range share.Spec.Grants {
		sel, err := metav1.LabelSelectorAsSelector(&g.NamespaceSelector)
		if err == nil && !sel.Empty() && sel.Matches(labels.Set(ns.Labels)) && g.Access.Allows(ap.Spec.Access) {
			return "", nil
		}
	}
	return "the share does not grant namespace " + ns.Name + " this access", nil
}

// errNotOurs: an access point bears the request's name and is not what the request asks for.
var errNotOurs = errors.New("the access point of this name is not the request's")

// create makes the access point of a request, or finds the one made and not recorded.
func (r *Reconciler) create(ctx context.Context, ap *sharedfsv1alpha1.FilesystemShareAccessPoint, want Request) (string, error) {
	// The finalizer first: an access point made and then forgotten would never be deleted.
	if !controllerutil.ContainsFinalizer(ap, Finalizer) {
		patch := client.MergeFrom(ap.DeepCopy())
		controllerutil.AddFinalizer(ap, Finalizer)
		if err := r.Patch(ctx, ap, patch); err != nil {
			return "", err
		}
	}
	// Where it is about to be made, so that one made and not recorded is looked for there, and only
	// there, even if this controller is told about other file systems later.
	if ap.Status.FileSystemID != want.FileSystemID {
		before := ap.DeepCopy()
		ap.Status.FileSystemID = want.FileSystemID
		if err := r.Status().Patch(ctx, ap, client.MergeFrom(before)); err != nil {
			return "", err
		}
	}
	id, err := r.AWS.Find(ctx, want.FileSystemID, want.Name)
	if err == nil && id != "" {
		// Its name is not proof enough to own, and later delete: it has to be what would be made.
		var got Info
		if got, err = r.AWS.Describe(ctx, id); err == nil {
			if why := differs(want, got, false); why != "" {
				if err := r.report(ctx, ap, sharedfsv1alpha1.ReasonAccessPointMismatch,
					fmt.Sprintf("access point %s has this request's name and %s", id, why)); err != nil {
					return "", err
				}
				return "", errNotOurs
			}
		}
	}
	if err == nil && id == "" {
		id, err = r.AWS.Create(ctx, want)
	}
	if err != nil {
		if rerr := r.report(ctx, ap, sharedfsv1alpha1.ReasonAccessPointFailed, reason(err)); rerr != nil {
			return "", rerr
		}
		return "", err
	}
	before := ap.DeepCopy()
	ap.Status.AccessPointID, ap.Status.Created = id, true
	return id, r.Status().Patch(ctx, ap, client.MergeFrom(before))
}

// wanted is the access point the share says the request stands for, and the id the admin gave for
// it, if any. Everything comes from the share; the request only says which path and access.
func (r *Reconciler) wanted(ap *sharedfsv1alpha1.FilesystemShareAccessPoint, share *sharedfsv1alpha1.FilesystemShare) (Request, string, error) {
	if share.Spec.Source == nil || share.Spec.Source.S3Files == nil {
		return Request{}, "", errors.New("the share names no file system")
	}
	src := share.Spec.Source.S3Files
	if !slices.Contains(r.FileSystems, src.FileSystemID) {
		return Request{}, "", fmt.Errorf("file system %s is not one this controller acts on", src.FileSystemID)
	}
	tmpl, err := sharepath.Parse(share.Spec.Path)
	if err != nil {
		return Request{}, "", err
	}
	if tmpl.PerNamespace() == (ap.Spec.Namespace == "") {
		return Request{}, "", fmt.Errorf("namespace %q does not go with path %s", ap.Spec.Namespace, share.Spec.Path)
	}
	path, err := tmpl.Expand(ap.Spec.Namespace)
	if err != nil {
		return Request{}, "", err
	}
	if path != ap.Spec.Path || ap.Name != Name(share.UID, path, ap.Spec.Access) {
		return Request{}, "", fmt.Errorf("path %s is not the share's", ap.Spec.Path)
	}
	want := Request{
		Token: string(ap.UID), Name: "sharedfs-" + string(ap.UID), FileSystemID: src.FileSystemID, Root: "/" + strings.TrimPrefix(path, "/"),
		Tags: map[string]string{"sharedfs.io/share": share.Name, "sharedfs.io/share-uid": string(share.UID), "sharedfs.io/access": string(ap.Spec.Access)},
	}
	if p := share.Spec.Provision; p == nil && src.AccessPoints == (sharedfsv1alpha1.AccessPoints{}) {
		return Request{}, "", errors.New("provision is required: without it the access point acts as no user of its own")
	}
	if p := share.Spec.Provision; p != nil {
		if p.UID <= 0 {
			return Request{}, "", errors.New("provision.uid must be above 0")
		}
		mode := p.Mode
		if len(mode) == 5 {
			mode = mode[1:] // "02770": AWS takes three or four digits
		}
		want.User, want.Mode = &User{UID: p.UID, GID: p.GID}, mode
	}
	supplied := src.AccessPoints.ReadWrite
	if ap.Spec.Access == sharedfsv1alpha1.AccessReadOnly {
		supplied = src.AccessPoints.ReadOnly
	}
	given := src.AccessPoints.ReadWrite != "" || src.AccessPoints.ReadOnly != ""
	if given && supplied == "" {
		return Request{}, "", fmt.Errorf("the share lists access points and none for %s", ap.Spec.Access)
	}
	return want, supplied, nil
}

// differs says how an access point is not what was wanted, or "".
func differs(want Request, got Info, supplied bool) string {
	switch {
	case got.FileSystemID != want.FileSystemID:
		return fmt.Sprintf("is of file system %s, not %s", got.FileSystemID, want.FileSystemID)
	case strings.TrimSuffix(got.Root, "/") != strings.TrimSuffix(want.Root, "/"):
		return fmt.Sprintf("is rooted at %s, not %s", got.Root, want.Root)
	case got.User == nil:
		return "enforces no user: Pods would act as whoever they run as, root included"
	case got.User.UID == 0:
		return "acts as root"
	case !supplied && want.User != nil && *got.User != *want.User:
		return "does not act as the user of provision"
	}
	return ""
}

func ready(ap *sharedfsv1alpha1.FilesystemShareAccessPoint, ok bool, reason, msg string) {
	status := metav1.ConditionFalse
	if ok {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&ap.Status.Conditions, metav1.Condition{
		Type: sharedfsv1alpha1.ConditionReady, Status: status, Reason: reason, Message: msg, ObservedGeneration: ap.Generation,
	})
}

// report says why a request is not ready.
func (r *Reconciler) report(ctx context.Context, ap *sharedfsv1alpha1.FilesystemShareAccessPoint, reason, msg string) error {
	// A mismatch stops the share. It stays until a check passes: an error that comes after it says
	// nothing about the access point being right.
	if cur := meta.FindStatusCondition(ap.Status.Conditions, sharedfsv1alpha1.ConditionReady); cur != nil &&
		cur.Reason == sharedfsv1alpha1.ReasonAccessPointMismatch && reason != sharedfsv1alpha1.ReasonAccessPointMismatch {
		return nil
	}
	before := ap.DeepCopy()
	ready(ap, false, reason, msg)
	return r.patchStatus(ctx, ap, before)
}

func (r *Reconciler) patchStatus(ctx context.Context, ap, before *sharedfsv1alpha1.FilesystemShareAccessPoint) error {
	if equality.Semantic.DeepEqual(&before.Status, &ap.Status) {
		return nil
	}
	return client.IgnoreNotFound(r.Status().Patch(ctx, ap, client.MergeFrom(before)))
}

// finalize deletes an access point the controller made, once no volume names it.
func (r *Reconciler) finalize(ctx context.Context, ap *sharedfsv1alpha1.FilesystemShareAccessPoint) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(ap, Finalizer) {
		return ctrl.Result{}, nil
	}
	// Not ready before the volumes are listed, so that the core names it in no new one; and a moment
	// for a volume it was about to make.
	if meta.IsStatusConditionTrue(ap.Status.Conditions, sharedfsv1alpha1.ConditionReady) {
		if err := r.report(ctx, ap, sharedfsv1alpha1.ReasonAccessPointPending, "being deleted"); err != nil {
			return ctrl.Result{}, err
		}
		if r.Drain > 0 {
			return ctrl.Result{RequeueAfter: r.Drain}, nil
		}
	}
	id := ap.Status.AccessPointID
	if !ap.Status.Created {
		id = "" // an admin's access point is never deleted
		if ap.Status.AccessPointID == "" && ap.Status.FileSystemID != "" {
			// Made, perhaps, and the record of it lost.
			found, err := r.AWS.Find(ctx, ap.Status.FileSystemID, "sharedfs-"+string(ap.UID))
			if err != nil {
				return ctrl.Result{}, err
			}
			id = found
		}
	}
	if id != "" {
		_, err := r.AWS.Describe(ctx, id)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return ctrl.Result{}, err
		}
		if err == nil { // one already gone from AWS waits for no volume
			var pvs corev1.PersistentVolumeList
			if err := r.Live.List(ctx, &pvs); err != nil {
				return ctrl.Result{}, err
			}
			for i := range pvs.Items {
				if csi := pvs.Items[i].Spec.CSI; csi != nil && strings.HasSuffix(csi.VolumeHandle, ":"+id) {
					return ctrl.Result{RequeueAfter: soon}, nil
				}
			}
			if err := r.AWS.Delete(ctx, id); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	patch := client.MergeFrom(ap.DeepCopy())
	controllerutil.RemoveFinalizer(ap, Finalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Patch(ctx, ap, patch))
}

// requestsOfShare brings a share's requests back when the share is first seen or changes.
func (r *Reconciler) requestsOfShare(ctx context.Context, o client.Object) []reconcile.Request {
	var list sharedfsv1alpha1.FilesystemShareAccessPointList
	if err := r.List(ctx, &list, client.MatchingLabels{sharedfsv1alpha1.LabelShareUID: string(o.GetUID())}); err != nil {
		return nil
	}
	out := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: list.Items[i].Name}})
	}
	return out
}

// SetupWithManager sets up the controller with the Manager. Its own status writes do not bring a
// request back: failures are retried with backoff.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&sharedfsv1alpha1.FilesystemShareAccessPoint{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&sharedfsv1alpha1.FilesystemShare{}, handler.EnqueueRequestsFromMapFunc(r.requestsOfShare),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("accesspoint").
		Complete(r)
}
