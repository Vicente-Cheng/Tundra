package controller

import (
	"encoding/json"
	"net/netip"
	"strings"
	"time"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	"github.com/Vicente-Cheng/Tundra/internal/fencing"
	"github.com/Vicente-Cheng/Tundra/internal/recovery"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	app "k8s.io/api/apps/v1"
	coordination "k8s.io/api/coordination/v1"
	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("Standard HA reconciliation", func() {
	var e *api.NFSExport
	var svc core.Service
	var journal *core.ConfigMap
	var namespace string

	encode := func(v any) string {
		GinkgoHelper()
		b, err := json.Marshal(v)
		Expect(err).NotTo(HaveOccurred())
		return string(b)
	}
	reconciler := func() *NFSExportReconciler {
		return &NFSExportReconciler{Client: k8sClient, Reader: k8sClient, Scheme: k8sClient.Scheme(), HANamespace: namespace}
	}
	step := func(want string) {
		GinkgoHelper()
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(e)}
		_, err := reconciler().Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		e = &api.NFSExport{}
		Expect(k8sClient.Get(ctx, req.NamespacedName, e)).To(Succeed())
		ready := meta.FindStatusCondition(e.Status.Conditions, "Ready")
		Expect(ready.Reason).To(Equal(want), ready.Message)
		if want != "Available" {
			Expect(e.Status.Endpoint).To(BeNil())
			Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		}
		err = k8sClient.Get(ctx, client.ObjectKey{Namespace: e.Namespace, Name: resourceName(e)}, &app.Deployment{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "ordinary deployment bypassed provider")
	}
	read := func() recovery.Checkpoint {
		GinkgoHelper()
		key := client.ObjectKeyFromObject(journal)
		journal = &core.ConfigMap{}
		Expect(k8sClient.Get(ctx, key, journal)).To(Succeed())
		var c recovery.Checkpoint
		Expect(json.Unmarshal([]byte(journal.Data[checkpointKey]), &c)).To(Succeed())
		return c
	}
	BeforeEach(func() {
		ns := &core.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "provider-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		namespace = ns.Name
		pvc := &core.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "default", GenerateName: "ha-pvc-"},
			Spec: core.PersistentVolumeClaimSpec{AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
				Resources: core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: resource.MustParse("32Mi")}}}}
		Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
		e = standardExport(pvc.Name)
		Expect(k8sClient.Create(ctx, e)).To(Succeed())
		journal = &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "tundra-ha-" + string(e.UID), Namespace: namespace}, Data: map[string]string{}}
	})
	prepare := func() {
		GinkgoHelper()
		for range 4 {
			step("Initializing")
		}
		step("HAProviderPending")
		svc = core.Service{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: e.Namespace, Name: resourceName(e)}, &svc)).To(Succeed())
		Expect(k8sClient.Create(ctx, journal)).To(Succeed())
		step("Initializing")
		step("HAWriterPending")
	}
	enroll := func(podUID string, end time.Time) (recovery.Checkpoint, observation) {
		GinkgoHelper()
		op := fencing.Operation{ProviderID: "test", ClusterID: "cluster", ID: "transfer", ExportUID: string(e.UID), Generation: e.Generation,
			ServiceUID: string(svc.UID), ClusterIP: netip.MustParseAddr(svc.Spec.ClusterIP), ExportPath: e.Spec.ExportPath, HandleKeyDigest: e.Status.HandleKeyDigest,
			Data: fencing.Volume{ClaimUID: e.Status.SourcePVCUID, VolumeID: "disk-a"}, State: fencing.Volume{ClaimUID: e.Status.StatePVCUID, VolumeID: "disk-b"},
			Source: fencing.Writer{NodeUID: "a", InstanceID: "old", PodUID: "primary"}, SourceIP: netip.MustParseAddr("10.42.0.5"),
			Successor: fencing.Writer{NodeUID: "b", InstanceID: "new", PodUID: podUID}, PreviousEpoch: 3}
		f := fencing.FenceRequest{Operation: op, Decision: fencing.Decision{Term: 1, Ref: "hold", ExpiresAt: end}}
		c, err := recovery.Begin(f, "plan", "sha256:"+strings.Repeat("a", 64), end.Add(-time.Minute))
		Expect(err).NotTo(HaveOccurred())
		journal.Data = map[string]string{checkpointKey: encode(c)}
		Expect(k8sClient.Update(ctx, journal)).To(Succeed())
		step("AwaitFence")
		return c, observation{Version: c.Version, ObservedAt: time.Now(),
			View: fencing.StandardView{Operation: op, PlanDigest: c.Transfer.PlanDigest, SpecDigest: c.Transfer.SpecDigest,
				AdmissionClosed: true, BackendGone: true, ClientsPrepared: true},
			Status: fencing.Status{Proof: fencing.Proof{Operation: op, Epoch: 4, Ref: "proof", ExpiresAt: end,
				SourceIsolated: true, DataExclusive: true, StateExclusive: true}}}
	}
	It("keeps the default installation offline and ignores tenant journals", func() {
		namespace = ""
		step("HADisabled")
		Expect(e.Status.HA).To(BeNil())
		namespace = journal.Namespace
		tenant := journal.DeepCopy()
		tenant.Namespace = e.Namespace
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		prepare()
		Expect(e.Status.HA.JournalUID).To(Equal(string(journal.UID)))
		Expect(k8sClient.Delete(ctx, journal)).To(Succeed())
		step("HAJournalLost")
		tenant = &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: journal.Name, Namespace: namespace}}
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		step("HAJournalChanged")
	})
	It("reports only an expired pinned heartbeat and never starts a transfer", func() {
		e = standardExport(e.Spec.Source.PersistentVolumeClaim.ClaimName)
		e.Spec.FastFailureDetection = true
		Expect(k8sClient.Create(ctx, e)).To(Succeed())
		journal.Name = journalPrefix + string(e.UID)
		prepare()
		live := serving{ExportUID: string(e.UID), Generation: e.Generation, ServiceUID: string(svc.UID),
			PodUID: "source", ContainerID: "container", RunID: "run", ObservedAt: time.Now()}
		journal.Data = map[string]string{servingKey: encode(live)}
		Expect(k8sClient.Update(ctx, journal)).To(Succeed())
		lease := &coordination.Lease{ObjectMeta: metav1.ObjectMeta{Name: journal.Name, Namespace: namespace},
			Spec: coordination.LeaseSpec{HolderIdentity: ptr.To(live.PodUID), LeaseDurationSeconds: ptr.To(int32(7)),
				RenewTime: ptr.To(metav1.NewMicroTime(time.Now().Add(-8 * time.Second)))}}
		tenant := lease.DeepCopy()
		tenant.Namespace = e.Namespace
		Expect(k8sClient.Create(ctx, tenant)).To(Succeed())
		step("HALeaseMissing")
		Expect(k8sClient.Create(ctx, lease)).To(Succeed())
		step("HALeasePending")
		Expect(e.Status.HA.LeaseUID).To(BeEmpty())
		update := func(ago time.Duration, holder string, duration int32, reason string) {
			GinkgoHelper()
			lease.Spec.HolderIdentity = &holder
			lease.Spec.LeaseDurationSeconds = &duration
			lease.Spec.RenewTime = ptr.To(metav1.NewMicroTime(time.Now().Add(-ago)))
			Expect(k8sClient.Update(ctx, lease)).To(Succeed())
			step(reason)
			Expect(e.Status.HA.OperationID).To(BeEmpty())
		}
		update(0, live.PodUID, 7, "EndpointPending")
		pinned := string(lease.UID)
		Expect(e.Status.HA.LeaseUID).To(Equal(pinned))
		update(8*time.Second, live.PodUID, 7, "HAHeartbeatExpired")
		update(8*time.Second, "other", 7, "HALeaseInvalid")
		update(0, live.PodUID, 70, "HALeaseInvalid")
		update(-time.Minute, live.PodUID, 7, "HALeaseInvalid")
		update(0, live.PodUID, 7, "EndpointPending")
		Expect(k8sClient.Delete(ctx, lease)).To(Succeed())
		step("HALeaseMissing")
		lease.ObjectMeta = metav1.ObjectMeta{Name: journal.Name, Namespace: namespace}
		Expect(k8sClient.Create(ctx, lease)).To(Succeed())
		step("HALeaseInvalid")
		Expect(e.Status.HA.LeaseUID).To(Equal(pinned))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(journal), journal)).To(Succeed())
		Expect(journal.Data).To(Equal(map[string]string{servingKey: encode(live)}))
	})
	It("rejects stale evidence, a competing write and deadline extension", func() {
		prepare()
		c, obs := enroll("successor", time.Now().Add(time.Minute))
		for _, stale := range []observation{{Version: c.Version, ObservedAt: time.Now().Add(-time.Minute)}, {ObservedAt: time.Now()}} {
			journal.Data[observationKey] = encode(stale)
			Expect(k8sClient.Update(ctx, journal)).To(Succeed())
			step("AwaitFence")
			Expect(read().Version).To(Equal(c.Version))
		}
		journal.Data[observationKey] = encode(obs)
		Expect(k8sClient.Update(ctx, journal)).To(Succeed())
		stale := journal.DeepCopy()
		journal.Data["concurrent"] = "change"
		Expect(k8sClient.Update(ctx, journal)).To(Succeed())
		Expect(apierrors.IsConflict(reconciler().advanceHA(ctx, e, stale, &c))).To(BeTrue())
		c = read()
		c.Transfer.Deadline = c.Transfer.Deadline.Add(time.Hour)
		journal.Data[checkpointKey] = encode(c)
		Expect(k8sClient.Update(ctx, journal)).To(Succeed())
		step("HAInvalidCheckpoint")
	})
	It("withholds the reset intent while Kubernetes still routes to a backend", func() {
		prepare()
		_, obs := enroll("successor", time.Now().Add(time.Minute))
		slice := &discovery.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: e.Namespace, GenerateName: "old-", Labels: map[string]string{
			discovery.LabelServiceName: svc.Name}}, AddressType: discovery.AddressTypeIPv4,
			Endpoints: []discovery.Endpoint{{Addresses: []string{"10.42.0.5"}}}}
		Expect(k8sClient.Create(ctx, slice)).To(Succeed())
		journal.Data[observationKey] = encode(obs)
		Expect(k8sClient.Update(ctx, journal)).To(Succeed())
		step("AwaitFence")
		c := read()
		Expect(c.Version.Revision).To(Equal(uint64(2)))
		Expect(c.Intent).To(Equal(fencing.NoIntent))
	})
	It("stops at the deadline even without an observation", func() {
		prepare()
		enroll("successor", time.Now().Add(-time.Minute))
		step("ManualRequired")
		Expect(read().Transfer.Reason).To(Equal("transfer deadline expired"))
		step("ManualRequired")
	})
	It("recovers across reconcilers and requires the same live run after grace", func() {
		prepare()
		pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: e.Namespace, GenerateName: "successor-", Labels: svc.Spec.Selector},
			Spec: core.PodSpec{RestartPolicy: core.RestartPolicyNever, Containers: []core.Container{{Name: "arcticwolf", Image: "test"}}}}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		c, obs := enroll(string(pod.UID), time.Now().Add(time.Minute))
		send := func(want string) {
			GinkgoHelper()
			obs.Version = c.Version
			obs.ObservedAt = time.Now()
			journal.Data[checkpointKey] = encode(c)
			journal.Data[observationKey] = encode(obs)
			Expect(k8sClient.Update(ctx, journal)).To(Succeed())
			step(want)
			c = read()
			Expect(journal.Data).NotTo(HaveKey(observationKey))
		}
		send("AwaitResets")
		Expect(c.Intent).To(Equal(fencing.RequestResets))
		Expect(c.ReserveResets(c.Version, obs.Status, time.Now())).To(Succeed())
		Expect(c.Elect(c.Version)).To(Succeed())
		obs.View.ResetsConfirmed, obs.View.OldTransportsGone = true, true
		send("AwaitStart")
		Expect(c.Intent).To(Equal(fencing.RequestStandardStart))
		a := *c.Transfer.Approval
		Expect(a.Decision.Term).To(Equal(uint64(2)))
		Expect(obs.Status.IssueStandard(a, a, "grant", time.Now())).To(Succeed())
		send("AwaitStart")
		op := c.Transfer.Operation
		run := fencing.StandardStart{Operation: op, Writer: op.Successor, Ref: c.Transfer.StartRef, RunID: "run", SpecDigest: c.Transfer.SpecDigest}
		Expect(obs.Status.ReserveStandard(run, a, time.Now())).To(Succeed())
		obs.View.Start = &fencing.StandardRun{Writer: op.Successor, StartRef: run.Ref, RunID: run.RunID, ProofRef: c.Transfer.ProofRef,
			PlanDigest: c.Transfer.PlanDigest, SpecDigest: run.SpecDigest, Serving: true}
		send("VerifyService")
		obs.View.Start.Grace = &fencing.GraceSummary{Recorded: 2, Notified: 2, Granted: 2}
		obs.View.Start.PostGraceIO, obs.View.Start.RoutesVerified = true, true
		send("HAWriterPending")
		Expect(e.Status.HA.Phase).To(Equal("Available"))
		live := serving{ExportUID: string(e.UID), Generation: e.Generation, ServiceUID: string(svc.UID), PodUID: string(pod.UID),
			ContainerID: "containerd://original", RunID: run.RunID, ObservedAt: time.Now()}
		journal.Data[servingKey] = encode(live)
		Expect(k8sClient.Update(ctx, journal)).To(Succeed())
		step("EndpointPending")
		pod.Status = core.PodStatus{Phase: core.PodRunning, PodIP: "10.42.1.9", ContainerStatuses: []core.ContainerStatus{
			{Name: "arcticwolf", Ready: true, ContainerID: live.ContainerID}}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		slice := &discovery.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: e.Namespace, GenerateName: "writer-", Labels: map[string]string{
			discovery.LabelServiceName: svc.Name, discovery.LabelManagedBy: "endpointslice-controller.k8s.io"}},
			AddressType: discovery.AddressTypeIPv4, Endpoints: []discovery.Endpoint{{
				Addresses: []string{pod.Status.PodIP}, TargetRef: &core.ObjectReference{Kind: "Pod", Namespace: e.Namespace, Name: pod.Name, UID: pod.UID},
				Conditions: discovery.EndpointConditions{Ready: ptr.To(true), Serving: ptr.To(true)}}}}
		Expect(ctrl.SetControllerReference(&svc, slice, k8sClient.Scheme())).To(Succeed())
		Expect(k8sClient.Create(ctx, slice)).To(Succeed())
		step("Available")
		Expect(e.Status.Endpoint.Server).To(Equal(svc.Spec.ClusterIP))
		Expect(e.Status.Endpoint.MountOptions).To(Equal([]string{"nfsvers=3", "tcp"}))
		live.ContainerID = "containerd://replacement"
		journal.Data[servingKey] = encode(live)
		Expect(k8sClient.Update(ctx, journal)).To(Succeed())
		step("EndpointPending")
		live.ObservedAt = time.Now().Add(-time.Minute)
		journal.Data[servingKey] = encode(live)
		Expect(k8sClient.Update(ctx, journal)).To(Succeed())
		step("HAWriterPending")
	})
})

var _ = It("routes only release journal events to their exact Standard HA export", func() {
	e := &api.NFSExport{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "shared", UID: "original"}}
	e.Spec.HAMode = "Standard"
	other := e.DeepCopy()
	other.Namespace, other.UID, other.Spec.HAMode = "other", "ordinary", "Disabled"
	cache := fake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(e, other).
		WithIndex(&api.NFSExport{}, journalIndex, referencedJournal).Build()
	r := &NFSExportReconciler{Client: cache, HANamespace: "release"}
	requests := func(ns, name string) []ctrl.Request {
		return r.journalRequests(ctx, &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}})
	}
	Expect(requests("release", "tundra-ha-original")).To(Equal([]ctrl.Request{{NamespacedName: client.ObjectKeyFromObject(e)}}))
	Expect(requests("tenant", "tundra-ha-original")).To(BeEmpty())
	Expect(requests("release", "tundra-ha-ordinary")).To(BeEmpty())
	Expect(requests("release", "tundra-ha-stale")).To(BeEmpty())
	Expect(requests("release", "original")).To(BeEmpty())
})
