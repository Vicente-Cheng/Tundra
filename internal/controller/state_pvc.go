package controller

import (
	"context"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func statePVCName(e *api.NFSExport) string {
	if state := e.Spec.Locking.State; state != nil && state.ExistingClaim != "" {
		return state.ExistingClaim
	}
	return resourceName(e) + "-state"
}

func managedStatePVC(e *api.NFSExport) *core.PersistentVolumeClaim {
	state := e.Spec.Locking.State
	// No owner reference. The recovery records must survive export deletion.
	meta := childMeta(e)
	meta.Name = statePVCName(e)
	claim := &core.PersistentVolumeClaim{
		ObjectMeta: meta,
		Spec: core.PersistentVolumeClaimSpec{
			AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
			VolumeMode:  ptr.To(core.PersistentVolumeFilesystem),
			Resources: core.VolumeResourceRequirements{
				Requests: core.ResourceList{core.ResourceStorage: state.ManagedSize()},
			},
		},
	}
	if state != nil && state.StorageClassName != "" {
		claim.Spec.StorageClassName = ptr.To(state.StorageClassName)
	}
	return claim
}

func writableFilesystem(pvc *core.PersistentVolumeClaim) bool {
	if ptr.Deref(pvc.Spec.VolumeMode, core.PersistentVolumeFilesystem) != core.PersistentVolumeFilesystem {
		return false
	}
	for _, mode := range pvc.Spec.AccessModes {
		switch mode {
		case core.ReadWriteOnce, core.ReadWriteOncePod, core.ReadWriteMany:
			return true
		}
	}
	return false
}

func (r *NFSExportReconciler) reconcileStatePVC(ctx context.Context, e *api.NFSExport) (string, string, error) {
	name := statePVCName(e)
	state := e.Spec.Locking.State
	managed := state == nil || state.ExistingClaim == ""
	if name == e.Spec.Source.PersistentVolumeClaim.ClaimName {
		return "InvalidStatePVC", "The state PVC must be separate from the source PVC", nil
	}
	if e.Status.StatePVCName != "" && e.Status.StatePVCName != name {
		return "StatePVCChanged", "Restore the original state PVC selection", nil
	}

	var claim core.PersistentVolumeClaim
	err := r.Reader.Get(ctx, client.ObjectKey{Namespace: e.Namespace, Name: name}, &claim)
	if apierrors.IsNotFound(err) {
		if e.Status.StatePVCUID != "" {
			return "StatePVCLost", "The recorded state PVC is missing. Refusing to create empty recovery storage.", nil
		}
		if !managed {
			return "StatePVCNotFound", "Waiting for the specified state PVC", nil
		}
		// A cached export can predate the status write that pinned the PVC.
		// Check the current revision before allocating retained storage.
		var current api.NFSExport
		if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(e), &current); err != nil {
			return "", "", err
		}
		if current.ResourceVersion != e.ResourceVersion {
			return "Initializing", "Waiting for the current export revision", nil
		}
		claim = *managedStatePVC(e)
		if err := r.Create(ctx, &claim); err != nil {
			return "", "", err
		}
	} else if err != nil {
		return "", "", err
	}

	if e.Status.StatePVCUID != "" && e.Status.StatePVCUID != string(claim.UID) {
		return "StatePVCReplaced", "The state PVC UID changed. Refusing to use replacement storage.", nil
	}
	if !claim.DeletionTimestamp.IsZero() {
		return "StatePVCDeleting", "The state PVC is terminating", nil
	}
	if claim.Status.Phase == core.ClaimLost {
		return "StatePVCLost", "The state PVC lost its volume", nil
	}
	if !writableFilesystem(&claim) {
		return "InvalidStatePVC", "Lock recovery requires a writable filesystem PVC", nil
	}
	// A retry can find a successful create whose status update failed.
	owner := claim.Labels[exportLabel]
	if owner != "" && owner != string(e.UID) {
		return "StatePVCConflict", "The state PVC belongs to another export", nil
	}
	if managed {
		if owner != string(e.UID) || len(claim.OwnerReferences) != 0 {
			return "StatePVCConflict", "An unrelated PVC occupies the managed state PVC name", nil
		}
		if state != nil && state.StorageClassName != "" && ptr.Deref(claim.Spec.StorageClassName, "") != state.StorageClassName {
			return "StatePVCChanged", "The managed state PVC uses a different storage class", nil
		}
		if claim.Spec.Resources.Requests.Storage().Cmp(state.ManagedSize()) != 0 {
			return "StatePVCChanged", "The managed state PVC has a different storage request", nil
		}
	}

	// Pending is valid for WaitForFirstConsumer. Pin the claim before a
	// future exporter can mount it, without waiting for a Pod to bind it.
	e.Status.StatePVCName = name
	e.Status.StatePVCUID = string(claim.UID)
	return "LockingUnsupported", "State PVC recorded. This controller does not yet support NFSv3 locking", nil
}
