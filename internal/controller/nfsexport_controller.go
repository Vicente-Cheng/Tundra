package controller

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"time"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	app "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
)

type NFSExportReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Reader      client.Reader
	Image       string
	clientList  string
	HANamespace string
}

// +kubebuilder:rbac:groups=storage.polr.io,resources=nfsexports,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.polr.io,resources=nfsexports/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=storage.polr.io,resources=nfsexports/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create
// +kubebuilder:rbac:groups="",resources=configmaps;services,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch

func (r *NFSExportReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var e api.NFSExport
	if err := r.Get(ctx, req.NamespacedName, &e); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !e.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	before := e.DeepCopy()
	endpoint, reason, message, err := r.sync(ctx, &e)
	if err != nil {
		reason = "ReconcileError"
		message = err.Error()
	}
	e.Status.Endpoint = endpoint
	e.Status.ObservedGeneration = e.Generation
	condition := metav1.ConditionFalse
	if endpoint != nil {
		condition = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&e.Status.Conditions, metav1.Condition{Type: "Ready", Status: condition, ObservedGeneration: e.Generation, Reason: reason, Message: message})
	if !equality.Semantic.DeepEqual(e.Status, before.Status) {
		if updateErr := r.Status().Update(ctx, &e); updateErr != nil {
			return ctrl.Result{}, updateErr
		}
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if e.Spec.HAMode == "Standard" && r.HANamespace != "" {
		// Recheck freshness, deadlines and backend health even without journal events.
		return ctrl.Result{RequeueAfter: 3 * time.Second}, nil
	}
	// Also observe EndpointSlice, Pod scheduling and volume-attach changes.
	return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
}

func (r *NFSExportReconciler) sync(ctx context.Context, e *api.NFSExport) (*api.Endpoint, string, string, error) {
	if e.Spec.FastFailureDetection && e.Spec.HAMode != "Standard" {
		return nil, "HAInvalid", "Fast failure detection requires Standard HA", nil
	}
	if e.Spec.HAMode == "Standard" {
		if r.HANamespace == "" {
			return nil, "HADisabled", "Standard HA is disabled on this controller", nil
		}
		if !lockingEnabled(e) || e.Spec.Service.Type == "LoadBalancer" {
			return nil, "HAInvalid", "Standard HA requires locking and ClusterIP", nil
		}
		if e.Status.HA == nil {
			e.Status.HA = &api.HAStatus{}
		}
	} else if e.Status.HA != nil || (e.Spec.HAMode != "" && e.Spec.HAMode != "Disabled") {
		return nil, "HAInvalid", "Refusing to change writer management", nil
	}
	var pvc core.PersistentVolumeClaim
	err := r.Reader.Get(ctx, client.ObjectKey{Namespace: e.Namespace, Name: e.Spec.Source.PersistentVolumeClaim.ClaimName}, &pvc)
	if apierrors.IsNotFound(err) {
		return nil, "PVCNotFound", "Waiting for the source PVC", r.stop(ctx, e)
	}
	if err != nil {
		return nil, "", "", err
	}
	if e.Status.SourcePVCUID != "" && e.Status.SourcePVCUID != string(pvc.UID) {
		return nil, "SourceReplaced", "Source PVC UID changed. Recreate the export to accept the new PVC.", r.stop(ctx, e)
	}
	if !pvc.DeletionTimestamp.IsZero() {
		return nil, "PVCDeleting", "Source PVC is terminating", r.stop(ctx, e)
	}
	if pvc.Spec.VolumeMode != nil && *pvc.Spec.VolumeMode == core.PersistentVolumeBlock {
		return nil, "UnsupportedVolumeMode", "ArcticWolf requires a filesystem PVC", r.stop(ctx, e)
	}
	if e.Status.SourcePVCUID == "" {
		e.Status.SourcePVCUID = string(pvc.UID)
		return nil, "Initializing", "Recording source PVC identity", nil
	}
	if lockingEnabled(e) {
		reason, message, err := r.reconcileStatePVC(ctx, e)
		if err != nil {
			return nil, "", "", err
		}
		if reason != "" {
			return nil, reason, message, r.stop(ctx, e)
		}
	}
	key, err := r.handleKey(ctx, e)
	if err != nil {
		return nil, "", "", err
	}
	if key == nil {
		return nil, "HandleKeyLost", "Restore the original signing key before resuming", r.stop(ctx, e)
	}
	if e.Status.HandleKeyDigest == "" {
		e.Status.HandleKeyDigest = digest(key)
		return nil, "Initializing", "Recording signing key identity", nil
	}

	// NSM must identify the server by the address clients mount.
	svc := desiredService(e)
	if e.Status.HA != nil && e.Status.HA.ServiceUID != "" {
		key := client.ObjectKeyFromObject(svc)
		svc = &core.Service{}
		if err := r.Reader.Get(ctx, key, svc); err != nil {
			return nil, "HAServiceLost", "Restore the pinned Service", client.IgnoreNotFound(err)
		}
		if string(svc.UID) != e.Status.HA.ServiceUID || !metav1.IsControlledBy(svc, e) ||
			!svc.DeletionTimestamp.IsZero() || svc.Spec.Type != core.ServiceTypeClusterIP ||
			!equality.Semantic.DeepEqual(svc.Spec.Ports, desiredService(e).Spec.Ports) ||
			!svc.Spec.PublishNotReadyAddresses || !equality.Semantic.DeepEqual(svc.Spec.Selector, childMeta(e).Labels) {
			return nil, "HAServiceChanged", "Pinned Service identity or routing changed", nil
		}
	} else if err := r.apply(ctx, e, svc); err != nil {
		return nil, "", "", err
	}
	if lockingEnabled(e) && (svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == core.ClusterIPNone) {
		return nil, "AddressPending", "Waiting for a ClusterIP for lock notifications", r.stop(ctx, e)
	}
	config := exportConfig(e, r.clientList, svc.Spec.ClusterIP)
	cm := &core.ConfigMap{ObjectMeta: childMeta(e), Data: map[string]string{"config.toml": config}}
	if e.Status.HA != nil {
		if err := r.apply(ctx, e, cm); err != nil {
			return nil, "", "", err
		}
		if e.Status.HA.ServiceUID == "" {
			e.Status.HA.ServiceUID = string(svc.UID)
			return nil, "Initializing", "Recording Standard HA Service identity", nil
		}
		return r.reconcileHA(ctx, e, svc)
	}
	deploy := desiredDeployment(e, r.Image, config)
	for _, obj := range []client.Object{cm, deploy} {
		if err := r.apply(ctx, e, obj); err != nil {
			return nil, "", "", err
		}
	}
	if !deploy.DeletionTimestamp.IsZero() || deploy.Status.ObservedGeneration != deploy.Generation || deploy.Status.UpdatedReplicas != 1 || deploy.Status.ReadyReplicas != 1 || deploy.Status.Replicas != 1 {
		msg, err := r.podMessage(ctx, e)
		return nil, "ExporterPending", msg, err
	}
	var slices discovery.EndpointSliceList
	if err := r.List(ctx, &slices, client.InNamespace(e.Namespace), client.MatchingLabels{discovery.LabelServiceName: svc.Name}); err != nil {
		return nil, "", "", err
	}
	ready := false
	for _, slice := range slices.Items {
		for _, ep := range slice.Endpoints {
			// Early publication forces Ready even on starting and terminating
			// Pods. Serving still reflects the actual Pod readiness probe.
			if svc.Spec.PublishNotReadyAddresses && (!ptr.Deref(ep.Conditions.Serving, false) || ptr.Deref(ep.Conditions.Terminating, false)) {
				continue
			}
			if len(ep.Addresses) > 0 && ptr.Deref(ep.Conditions.Ready, false) {
				ready = true
			}
		}
	}
	if !ready {
		return nil, "EndpointPending", "Waiting for a ready Service endpoint", nil
	}
	server := svc.Spec.ClusterIP
	if svc.Spec.Type == core.ServiceTypeLoadBalancer {
		server = ""
		for _, ing := range svc.Status.LoadBalancer.Ingress {
			server = ing.IP
			if server == "" {
				server = ing.Hostname
			}
			if server != "" {
				break
			}
		}
	}
	if server == "" {
		return nil, "AddressPending", "Waiting for a Service address", nil
	}
	options := []string{"nfsvers=3", "tcp"}
	if !lockingEnabled(e) {
		options = append(options, "nolock")
	}
	return &api.Endpoint{Server: server, Share: e.Spec.ExportPath, MountOptions: options}, "Available", "Exporter and Service endpoint are ready", nil
}

func (r *NFSExportReconciler) stop(ctx context.Context, e *api.NFSExport) error {
	if e.Spec.HAMode == "Standard" {
		// Only the provider may change a writer's lifecycle.
		return nil
	}
	var d app.Deployment
	err := r.Get(ctx, client.ObjectKey{Namespace: e.Namespace, Name: resourceName(e)}, &d)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(&d, e) {
		return fmt.Errorf("deployment %s has a different owner", d.Name)
	}
	return client.IgnoreNotFound(r.Delete(ctx, &d, client.Preconditions{UID: &d.UID}, client.PropagationPolicy(metav1.DeletePropagationForeground)))
}

func (r *NFSExportReconciler) handleKey(ctx context.Context, e *api.NFSExport) ([]byte, error) {
	secret := &core.Secret{ObjectMeta: childMeta(e)}
	err := r.Reader.Get(ctx, client.ObjectKeyFromObject(secret), secret)
	if apierrors.IsNotFound(err) {
		if e.Status.HandleKeyDigest != "" {
			return nil, nil
		}
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		secret.Data = map[string][]byte{"handle.key": key}
		secret.Immutable = ptr.To(true)
		if err := ctrl.SetControllerReference(e, secret, r.Scheme); err != nil {
			return nil, err
		}
		if err := r.Create(ctx, secret); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if !metav1.IsControlledBy(secret, e) {
		return nil, nil
	}
	key := secret.Data["handle.key"]
	if len(key) < 32 || (e.Status.HandleKeyDigest != "" && e.Status.HandleKeyDigest != digest(key)) {
		return nil, nil
	}
	return key, nil
}

func (r *NFSExportReconciler) podMessage(ctx context.Context, e *api.NFSExport) (string, error) {
	var pods core.PodList
	if err := r.List(ctx, &pods, client.InNamespace(e.Namespace), client.MatchingLabels{exportLabel: string(e.UID)}); err != nil {
		return "", err
	}
	for _, pod := range pods.Items {
		for _, c := range pod.Status.Conditions {
			if c.Type == core.PodScheduled && c.Status == core.ConditionFalse {
				return c.Message, nil
			}
		}
		for _, c := range pod.Status.ContainerStatuses {
			if w := c.State.Waiting; w != nil {
				return w.Reason + " " + w.Message, nil
			}
		}
	}
	return "Waiting for ArcticWolf Pod readiness; inspect Pod events for volume mount or attach errors", nil
}

const claimIndex = "referencedPVC"

func referencedPVCs(obj client.Object) []string {
	e := obj.(*api.NFSExport)
	names := []string{e.Spec.Source.PersistentVolumeClaim.ClaimName}
	if lockingEnabled(e) {
		names = append(names, statePVCName(e))
	}
	return names
}

func (r *NFSExportReconciler) SetupWithManager(mgr ctrl.Manager) error {
	list, err := clientConfig(os.Getenv("ARCTICWOLF_CLIENTS"))
	if err != nil {
		return err
	}
	r.clientList = list
	r.Reader = mgr.GetAPIReader()
	r.Image = os.Getenv("ARCTICWOLF_IMAGE")
	if r.Image == "" {
		r.Image = "arcticwolf:a3d078d"
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &api.NFSExport{}, claimIndex, referencedPVCs); err != nil {
		return err
	}
	pvcRequests := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []ctrl.Request {
		var list api.NFSExportList
		if err := r.List(ctx, &list, client.InNamespace(obj.GetNamespace()), client.MatchingFields{claimIndex: obj.GetName()}); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "Cannot list PVC exports")
			return nil
		}
		var requests []ctrl.Request
		for i := range list.Items {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
		return requests
	})
	b := ctrl.NewControllerManagedBy(mgr).For(&api.NFSExport{}).
		Owns(&app.Deployment{}).Owns(&core.Service{}).Owns(&core.ConfigMap{}).
		Owns(&core.Secret{}, builder.OnlyMetadata).Watches(&core.PersistentVolumeClaim{}, pvcRequests)
	if r.HANamespace != "" {
		if err := mgr.GetFieldIndexer().IndexField(context.Background(), &api.NFSExport{}, journalIndex, referencedJournal); err != nil {
			return err
		}
		b.Watches(&core.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.journalRequests))
	}
	return b.Complete(r)
}
