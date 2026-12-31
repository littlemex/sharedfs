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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	sharedfsv1alpha1 "github.com/littlemex/sharedfs/api/v1alpha1"
	"github.com/littlemex/sharedfs/internal/sharepath"
)

const (
	// recheck is how often a ready access point is looked at again.
	recheck = 10 * time.Minute
	soon    = 5 * time.Second
)

// Reconciler serves FilesystemShareAccessPoints.
type Reconciler struct {
	client.Client
	AWS API
	// FileSystems are the only file systems it acts on.
	FileSystems []string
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
	if err := r.Get(ctx, types.NamespacedName{Name: ap.Spec.ShareRef.Name}, &share); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if share.UID != ap.Spec.ShareRef.UID {
		return ctrl.Result{}, nil // of a share that is gone: garbage collection takes it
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
		// The finalizer first: an access point made and then forgotten would never be deleted.
		if !controllerutil.ContainsFinalizer(&ap, Finalizer) {
			patch := client.MergeFrom(ap.DeepCopy())
			controllerutil.AddFinalizer(&ap, Finalizer)
			if err := r.Patch(ctx, &ap, patch); err != nil {
				return ctrl.Result{}, err
			}
		}
		id, err = r.AWS.Create(ctx, want)
		if err != nil {
			if rerr := r.report(ctx, &ap, sharedfsv1alpha1.ReasonAccessPointFailed, err.Error()); rerr != nil {
				return ctrl.Result{}, rerr
			}
			return ctrl.Result{}, err
		}
		before := ap.DeepCopy()
		ap.Status.AccessPointID, ap.Status.Created = id, true
		if err := r.Status().Patch(ctx, &ap, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err // the token makes the next Create return the same one
		}
	}
	got, err := r.AWS.Describe(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return ctrl.Result{RequeueAfter: recheck}, r.report(ctx, &ap, sharedfsv1alpha1.ReasonAccessPointMismatch,
			fmt.Sprintf("access point %s does not exist", id))
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if why := differs(want, got, supplied != ""); why != "" {
		return ctrl.Result{RequeueAfter: recheck}, r.report(ctx, &ap, sharedfsv1alpha1.ReasonAccessPointMismatch,
			fmt.Sprintf("access point %s %s", id, why))
	}
	if !got.Available {
		return ctrl.Result{RequeueAfter: soon}, r.report(ctx, &ap, sharedfsv1alpha1.ReasonAccessPointPending, id+" is not available yet")
	}
	before := ap.DeepCopy()
	ap.Status.AccessPointID, ap.Status.FileSystemID, ap.Status.RootDirectory = id, got.FileSystemID, got.Root
	ready(&ap, true, sharedfsv1alpha1.ReasonVerified, "file system, root and user are as the share says")
	return ctrl.Result{RequeueAfter: recheck}, r.patchStatus(ctx, &ap, before)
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
		Token: string(ap.UID), FileSystemID: src.FileSystemID, Root: "/" + strings.TrimPrefix(path, "/"),
		Tags: map[string]string{"sharedfs.io/share": share.Name, "sharedfs.io/share-uid": string(share.UID), "sharedfs.io/access": string(ap.Spec.Access)},
	}
	if p := share.Spec.Provision; p != nil {
		if p.UID <= 0 {
			return Request{}, "", errors.New("provision.uid must be above 0")
		}
		want.User, want.Mode = &User{UID: p.UID, GID: p.GID}, p.Mode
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
	case got.User != nil && got.User.UID == 0:
		return "acts as root"
	case !supplied && want.User != nil && (got.User == nil || *got.User != *want.User):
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
	if id := ap.Status.AccessPointID; id != "" && ap.Status.Created {
		var pvs corev1.PersistentVolumeList
		if err := r.List(ctx, &pvs); err != nil {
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
	patch := client.MergeFrom(ap.DeepCopy())
	controllerutil.RemoveFinalizer(ap, Finalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Patch(ctx, ap, patch))
}

// SetupWithManager sets up the controller with the Manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&sharedfsv1alpha1.FilesystemShareAccessPoint{}).
		Named("accesspoint").
		Complete(r)
}
