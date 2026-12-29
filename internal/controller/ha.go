package controller

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	"github.com/Vicente-Cheng/Tundra/internal/fencing"
	"github.com/Vicente-Cheng/Tundra/internal/heartbeat"
	"github.com/Vicente-Cheng/Tundra/internal/recovery"
	coordination "k8s.io/api/coordination/v1"
	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	journalIndex   = "standardHAJournal"
	journalPrefix  = "tundra-ha-"
	checkpointKey  = "checkpoint.json"
	observationKey = "observation.json"
	servingKey     = "serving.json"
)

func referencedJournal(obj client.Object) []string {
	e := obj.(*api.NFSExport)
	if e.Spec.HAMode != "Standard" || e.UID == "" {
		return nil
	}
	return []string{journalPrefix + string(e.UID)}
}

// The provider journal has no cross-namespace owner reference. Use the event
// only to wake the export. Reconciliation re-reads and validates the journal.
func (r *NFSExportReconciler) journalRequests(ctx context.Context, obj client.Object) []ctrl.Request {
	if obj.GetNamespace() != r.HANamespace || !strings.HasPrefix(obj.GetName(), journalPrefix) {
		return nil
	}
	var exports api.NFSExportList
	if err := r.List(ctx, &exports, client.MatchingFields{journalIndex: obj.GetName()}); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Cannot find HA export for journal")
		return nil
	}
	var requests []ctrl.Request
	for i := range exports.Items {
		requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&exports.Items[i])})
	}
	return requests
}

// Only the infrastructure adapter writes observations. Each describes one
// exact journal version and may be consumed by a single successful patch.
type observation struct {
	Version      recovery.Version
	ObservedAt   time.Time
	View         fencing.StandardView
	Status       fencing.Status
	FencePending bool
}

// A terminal transfer is historical evidence, not ongoing service health.
// The provider refreshes this assertion for the current enrolled container.
type serving struct {
	ExportUID, ServiceUID, PodUID, ContainerID, RunID string
	Generation                                        int64
	ObservedAt                                        time.Time
}

func fresh(at, now time.Time) bool {
	return !at.After(now) && now.Sub(at) < 30*time.Second
}

func (r *NFSExportReconciler) reconcileHA(ctx context.Context, e *api.NFSExport, svc *core.Service) (*api.Endpoint, string, string, error) {
	h := e.Status.HA
	key := client.ObjectKey{Namespace: r.HANamespace, Name: journalPrefix + string(e.UID)}
	var journal core.ConfigMap
	if err := r.Reader.Get(ctx, key, &journal); err != nil {
		if apierrors.IsNotFound(err) && h.JournalUID == "" {
			return nil, "HAProviderPending", "Waiting for provider enrollment", nil
		}
		return nil, "HAJournalLost", "Provider journal unavailable", client.IgnoreNotFound(err)
	}
	if !journal.DeletionTimestamp.IsZero() || (h.JournalUID != "" && h.JournalUID != string(journal.UID)) {
		return nil, "HAJournalChanged", "Provider journal identity changed", nil
	}
	if h.JournalUID == "" {
		h.JournalUID = string(journal.UID)
		return nil, "Initializing", "Recording provider journal identity", nil
	}
	var c recovery.Checkpoint
	raw, exists := journal.Data[checkpointKey]
	if exists {
		if json.Unmarshal([]byte(raw), &c) != nil || !matchesCheckpoint(e, svc, &c) {
			return nil, "HAInvalidCheckpoint", "Invalid, stale or mismatched provider checkpoint", nil
		}
		if h.OperationID == "" {
			// Pin the entire enrollment before the first decision. A provider
			// cannot swap the plan or extend the deadline between observations.
			h.BindingDigest = bindingDigest(c.Transfer)
		} else if c.Transfer.Phase != fencing.Available && c.Transfer.Phase != fencing.ManualRequired {
			if err := r.advanceHA(ctx, e, &journal, &c); err != nil {
				return nil, "", "", err
			}
		}
		h.Phase = string(c.Transfer.Phase)
		h.OperationID = c.Version.OperationID
		h.Term = strconv.FormatUint(c.Version.Term, 10)
		h.Revision = strconv.FormatUint(c.Version.Revision, 10)
		switch c.Transfer.Phase {
		case fencing.ManualRequired:
			return nil, "ManualRequired", "Transfer stopped. Retain the fence and inspect the provider journal.", nil
		case fencing.Available:
			// Continue with live health checks for the exact reserved run.
		default:
			return nil, h.Phase, "Waiting for Standard HA transfer evidence", nil
		}
	} else if h.OperationID != "" {
		return nil, "HAJournalLost", "Recovery checkpoint disappeared", nil
	}
	var live serving
	if json.Unmarshal([]byte(journal.Data[servingKey]), &live) != nil ||
		live.ExportUID != string(e.UID) || live.Generation != e.Generation || live.ServiceUID != string(svc.UID) ||
		live.PodUID == "" || live.ContainerID == "" || live.RunID == "" || !fresh(live.ObservedAt, time.Now()) ||
		(exists && (live.PodUID != c.Transfer.Operation.Successor.PodUID || live.RunID != c.Transfer.RunID)) {
		return nil, "HAWriterPending", "Waiting for current provider confirmation of the serving writer", nil
	}
	if e.Spec.FastFailureDetection {
		reason, message, err := r.checkHeartbeat(ctx, key, h, live.PodUID)
		if reason != "" || err != nil {
			return nil, reason, message, err
		}
	}
	ready, err := r.writerReady(ctx, svc, live)
	if err != nil || !ready || !fresh(live.ObservedAt, time.Now()) {
		return nil, "EndpointPending", "Waiting for the single enrolled Service backend", err
	}
	return &api.Endpoint{Server: svc.Spec.ClusterIP, Share: e.Spec.ExportPath, MountOptions: []string{"nfsvers=3", "tcp"}}, "Available", "Provider writer and Service endpoint are ready", nil
}

// A missing, replaced or malformed Lease is not evidence of a missed
// renewal by the enrolled writer. No Lease state can authorize a transfer.
func (r *NFSExportReconciler) checkHeartbeat(ctx context.Context, key client.ObjectKey, h *api.HAStatus, podUID string) (string, string, error) {
	const duration = heartbeat.LeaseSeconds * time.Second
	var lease coordination.Lease
	if err := r.Reader.Get(ctx, key, &lease); err != nil {
		return "HALeaseMissing", "Waiting for the provider heartbeat Lease", client.IgnoreNotFound(err)
	}
	uid, spec := string(lease.UID), lease.Spec
	now := time.Now()
	if uid == "" || (h.LeaseUID != "" && h.LeaseUID != uid) || !lease.DeletionTimestamp.IsZero() ||
		ptr.Deref(spec.HolderIdentity, "") != podUID || ptr.Deref(spec.LeaseDurationSeconds, 0) != heartbeat.LeaseSeconds ||
		spec.RenewTime == nil || spec.RenewTime.IsZero() || spec.RenewTime.After(now) {
		return "HALeaseInvalid", "Check the pinned Lease, writer identity, duration and renewal time", nil
	}
	if now.Sub(spec.RenewTime.Time) >= duration {
		if h.LeaseUID == "" {
			return "HALeasePending", "Waiting for the first fresh writer heartbeat", nil
		}
		return "HAHeartbeatExpired", "Writer heartbeat expired. Verify the source and obtain independent fencing proof before takeover.", nil
	}
	h.LeaseUID = uid
	return "", "", nil
}

func bindingDigest(t fencing.StandardTransfer) string {
	pins := fencing.StandardTransfer{Operation: t.Operation, PlanDigest: t.PlanDigest, SpecDigest: t.SpecDigest, Deadline: t.Deadline}
	data, _ := json.Marshal(pins) // These fields have already round-tripped through JSON.
	return digest(data)
}

func matchesCheckpoint(e *api.NFSExport, svc *core.Service, c *recovery.Checkpoint) bool {
	h, t, v := e.Status.HA, c.Transfer, c.Version
	op := t.Operation
	if op.Validate() != nil || op.ExportUID != string(e.UID) || op.Generation != e.Generation ||
		op.ServiceUID != string(svc.UID) || op.ClusterIP.String() != svc.Spec.ClusterIP ||
		op.ExportPath != e.Spec.ExportPath || op.HandleKeyDigest != e.Status.HandleKeyDigest ||
		op.Data.ClaimUID != e.Status.SourcePVCUID || op.State.ClaimUID != e.Status.StatePVCUID ||
		v.OperationID != op.ID || v.Term == 0 || v.Revision == 0 {
		return false
	}
	if h.OperationID == "" {
		return t.Phase == fencing.AwaitFence && c.Intent == fencing.NoIntent && !c.ResetsReserved &&
			t.Approval == nil && !t.Deadline.IsZero() && t.PlanDigest != "" && t.SpecDigest != ""
	}
	if h.BindingDigest != bindingDigest(t) {
		return false
	}
	term, err := strconv.ParseUint(h.Term, 10, 64)
	rev, revErr := strconv.ParseUint(h.Revision, 10, 64)
	if err != nil || revErr != nil || v.OperationID != h.OperationID || v.Term < term || v.Revision < rev ||
		(v.Revision == rev && (v.Term != term || string(t.Phase) != h.Phase)) ||
		((h.Phase == "ManualRequired" || h.Phase == "Available") && v.Revision != rev) {
		return false
	}
	switch t.Phase {
	case fencing.AwaitFence, fencing.AwaitResets, fencing.AwaitStart, fencing.VerifyService, fencing.ManualRequired:
		return true
	case fencing.Available:
		return c.ResetsReserved && t.Approval != nil && t.RunID != "" && t.StartRef != "" && t.Grace != nil &&
			t.Grace.Notified == t.Grace.Recorded && t.Grace.Refused == 0
	}
	return false
}

// The provider serializes enrollment, election, reset reservation and launch
// with these writes. A checkpoint is never itself permission to act.
func (r *NFSExportReconciler) advanceHA(ctx context.Context, e *api.NFSExport, journal *core.ConfigMap, c *recovery.Checkpoint) error {
	var obs observation
	now := time.Now()
	if now.Before(c.Transfer.Deadline) {
		if json.Unmarshal([]byte(journal.Data[observationKey]), &obs) != nil ||
			obs.Version != c.Version || !fresh(obs.ObservedAt, now) {
			// Pending evidence cannot extend the original deadline.
			return nil
		}
	}
	// A provider report cannot override a backend still visible in Kubernetes.
	if obs.View.BackendGone && (c.Transfer.Phase == fencing.AwaitFence || c.Transfer.Phase == fencing.AwaitResets) {
		var slices discovery.EndpointSliceList
		if err := r.Reader.List(ctx, &slices, client.InNamespace(e.Namespace), client.MatchingLabels{discovery.LabelServiceName: resourceName(e)}); err != nil {
			return err
		}
		for _, slice := range slices.Items {
			if len(slice.Endpoints) != 0 {
				obs.View.BackendGone = false
			}
		}
	}
	var observeErr error
	if obs.FencePending {
		observeErr = fencing.ErrPending
	}
	if err := c.Advance(c.Version, obs.View, obs.Status, observeErr, time.Now()); err != nil {
		return err
	}
	encoded, err := json.Marshal(c)
	if err != nil {
		return err
	}
	var current api.NFSExport
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(e), &current); err != nil {
		return err
	}
	now = time.Now()
	if current.ResourceVersion != e.ResourceVersion || !current.DeletionTimestamp.IsZero() ||
		(c.Transfer.Phase != fencing.ManualRequired && (!fresh(obs.ObservedAt, now) || !now.Before(c.Transfer.Deadline) ||
			(c.Intent != fencing.NoIntent && !now.Before(obs.Status.Proof.ExpiresAt)))) {
		return apierrors.NewConflict(api.GroupVersion.WithResource("nfsexports").GroupResource(), e.Name, fencing.ErrConflict)
	}
	before := journal.DeepCopy()
	journal.Data[checkpointKey] = string(encoded)
	delete(journal.Data, observationKey)
	return r.Patch(ctx, journal, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func (r *NFSExportReconciler) writerReady(ctx context.Context, svc *core.Service, live serving) (bool, error) {
	var slices discovery.EndpointSliceList
	if err := r.Reader.List(ctx, &slices, client.InNamespace(svc.Namespace), client.MatchingLabels{discovery.LabelServiceName: svc.Name}); err != nil {
		return false, err
	}
	if len(slices.Items) != 1 {
		return false, nil
	}
	slice := &slices.Items[0]
	if !slice.DeletionTimestamp.IsZero() || !metav1.IsControlledBy(slice, svc) ||
		slice.Labels[discovery.LabelManagedBy] != "endpointslice-controller.k8s.io" ||
		slice.AddressType != discovery.AddressTypeIPv4 || len(slice.Endpoints) != 1 {
		return false, nil
	}
	ep := &slice.Endpoints[0]
	ref := ep.TargetRef
	if ref == nil || ref.Kind != "Pod" || ref.Namespace != svc.Namespace || string(ref.UID) != live.PodUID ||
		len(ep.Addresses) != 1 || !ptr.Deref(ep.Conditions.Ready, false) ||
		!ptr.Deref(ep.Conditions.Serving, false) || ptr.Deref(ep.Conditions.Terminating, false) {
		return false, nil
	}
	var pod core.Pod
	if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: svc.Namespace, Name: ref.Name}, &pod); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if string(pod.UID) != live.PodUID || pod.Status.PodIP != ep.Addresses[0] || !pod.DeletionTimestamp.IsZero() ||
		pod.Status.Phase != core.PodRunning || pod.Spec.HostNetwork || pod.Labels[exportLabel] != live.ExportUID ||
		pod.Spec.RestartPolicy != core.RestartPolicyNever || len(pod.Status.ContainerStatuses) != 1 {
		return false, nil
	}
	container := pod.Status.ContainerStatuses[0]
	return container.Name == "arcticwolf" && container.Ready && container.RestartCount == 0 && container.ContainerID == live.ContainerID, nil
}
