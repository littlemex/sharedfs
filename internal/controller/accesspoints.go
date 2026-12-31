package controller

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	sharedfsv1alpha1 "github.com/littlemex/sharedfs/api/v1alpha1"
	"github.com/littlemex/sharedfs/internal/accesspoint"
)

// +kubebuilder:rbac:groups=sharedfs.io,resources=filesystemshareaccesspoints,verbs=get;list;watch;create

// accessPointRequest finds or creates the request for one path and access of a share. The core
// writes only the request; the access-point controller, if installed, writes its status.
func accessPointRequest(ctx context.Context, c client.Client, share *sharedfsv1alpha1.FilesystemShare,
	namespace, path string, access sharedfsv1alpha1.Access) (*sharedfsv1alpha1.FilesystemShareAccessPoint, error) {
	name := accesspoint.Name(share.UID, path, access)
	var ap sharedfsv1alpha1.FilesystemShareAccessPoint
	err := c.Get(ctx, types.NamespacedName{Name: name}, &ap)
	if !apierrors.IsNotFound(err) {
		return &ap, err
	}
	ap = sharedfsv1alpha1.FilesystemShareAccessPoint{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{sharedfsv1alpha1.LabelShareUID: string(share.UID)}},
		Spec: sharedfsv1alpha1.FilesystemShareAccessPointSpec{
			ShareRef:  sharedfsv1alpha1.ShareReference{Name: share.Name, UID: share.UID},
			Namespace: namespace, Path: path, Access: access,
		},
	}
	if err := controllerutil.SetOwnerReference(share, &ap, c.Scheme()); err != nil {
		return nil, err
	}
	if err := c.Create(ctx, &ap); client.IgnoreAlreadyExists(err) != nil {
		return nil, err
	}
	return &ap, nil
}

// checkSuppliedAccessPoints asks for the access points an admin named to be looked at, and says
// what is known: a mismatch, which stops the share, or whether every one has been checked. An
// access point nobody has looked at is used as the admin states it.
func checkSuppliedAccessPoints(ctx context.Context, c client.Client, share *sharedfsv1alpha1.FilesystemShare) (mismatch string, verified bool, err error) {
	ids := share.Spec.Source.S3Files.AccessPoints
	verified = true
	for access, id := range map[sharedfsv1alpha1.Access]string{
		sharedfsv1alpha1.AccessReadWrite: ids.ReadWrite, sharedfsv1alpha1.AccessReadOnly: ids.ReadOnly,
	} {
		if id == "" {
			continue
		}
		ap, err := accessPointRequest(ctx, c, share, "", share.Spec.Path, access)
		if err != nil {
			return "", false, err
		}
		cond := meta.FindStatusCondition(ap.Status.Conditions, sharedfsv1alpha1.ConditionReady)
		switch {
		case cond != nil && cond.Reason == sharedfsv1alpha1.ReasonAccessPointMismatch:
			mismatch = fmt.Sprintf("the %s access point is not as this share says: %s", access, cond.Message)
			verified = false
		case cond == nil || cond.Status != metav1.ConditionTrue || ap.Status.AccessPointID != id:
			verified = false
		}
	}
	return mismatch, verified, nil
}

// accessPointChanged passes the events of a request that can change what the core does: its
// readiness, the reason, or the access point it names.
var accessPointChanged = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	x, y := e.ObjectOld.(*sharedfsv1alpha1.FilesystemShareAccessPoint), e.ObjectNew.(*sharedfsv1alpha1.FilesystemShareAccessPoint)
	c, d := meta.FindStatusCondition(x.Status.Conditions, sharedfsv1alpha1.ConditionReady), meta.FindStatusCondition(y.Status.Conditions, sharedfsv1alpha1.ConditionReady)
	return x.Status.AccessPointID != y.Status.AccessPointID || (c == nil) != (d == nil) ||
		(c != nil && (c.Status != d.Status || c.Reason != d.Reason))
}}
