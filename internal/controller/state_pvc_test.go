package controller

import (
	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	app "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("NLM recovery storage", func() {
	var e *api.NFSExport
	var r NFSExportReconciler
	var key client.ObjectKey

	claim := func(name string) *core.PersistentVolumeClaim {
		return &core.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
			Spec: core.PersistentVolumeClaimSpec{
				AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
				Resources:   core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: resource.MustParse("1Gi")}},
			},
		}
	}
	reconcile := func() string {
		GinkgoHelper()
		req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(e)}
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, e)).To(Succeed())
		if !meta.IsStatusConditionTrue(e.Status.Conditions, "Ready") {
			Expect(e.Status.Endpoint).To(BeNil())
		}
		return meta.FindStatusCondition(e.Status.Conditions, "Ready").Reason
	}
	readState := func() *core.PersistentVolumeClaim {
		GinkgoHelper()
		var pvc core.PersistentVolumeClaim
		Expect(k8sClient.Get(ctx, key, &pvc)).To(Succeed())
		return &pvc
	}
	missing := func() {
		GinkgoHelper()
		err := k8sClient.Get(ctx, key, &core.PersistentVolumeClaim{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected no state claim at %s", key)
	}

	BeforeEach(func() {
		r = NFSExportReconciler{Client: k8sClient, Reader: k8sClient, Scheme: k8sClient.Scheme(), Image: "test"}
		source := claim("")
		source.GenerateName = "source-"
		Expect(k8sClient.Create(ctx, source)).To(Succeed())
		e = &api.NFSExport{
			ObjectMeta: metav1.ObjectMeta{Namespace: source.Namespace, Name: source.Name},
			Spec: api.NFSExportSpec{
				Source:     api.ExportSource{PersistentVolumeClaim: api.PVCReference{ClaimName: source.Name}},
				ExportPath: "/data",
				Locking:    &api.ExportLocking{Enabled: true},
			},
		}
		Expect(k8sClient.Create(ctx, e)).To(Succeed())
		key = client.ObjectKey{Namespace: e.Namespace, Name: resourceName(e) + "-state"}
		Expect(reconcile()).To(Equal("Initializing"))
		Expect(e.Status.SourcePVCUID).To(Equal(string(source.UID)))
		missing()
	})

	It("publishes NLM only after rollout and reuses the same recovery claim across toggles", func() {
		child := client.ObjectKey{Namespace: e.Namespace, Name: resourceName(e)}
		var d app.Deployment
		Expect(reconcile()).To(Equal("Initializing"))
		state := readState()
		Expect(e.Status.StatePVCUID).To(Equal(string(state.UID)))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, child, &d))).To(BeTrue())
		Expect(reconcile()).To(Equal("Initializing"))
		keyDigest := e.Status.HandleKeyDigest
		var ip string
		var slice *discovery.EndpointSlice
		for _, enabled := range []bool{true, false, true} {
			if e.Spec.Locking.Enabled != enabled {
				e.Spec.Locking.Enabled = enabled
				Expect(k8sClient.Update(ctx, e)).To(Succeed())
			}
			Expect(reconcile()).To(Equal("ExporterPending"))
			Expect(k8sClient.Get(ctx, child, &d)).To(Succeed())
			Expect(d.DeletionTimestamp).To(BeNil())
			var svc core.Service
			var cm core.ConfigMap
			Expect(k8sClient.Get(ctx, child, &svc)).To(Succeed())
			Expect(k8sClient.Get(ctx, child, &cm)).To(Succeed())
			if ip == "" {
				ip = svc.Spec.ClusterIP
				Expect(ip).NotTo(BeEmpty())
				slice = &discovery.EndpointSlice{
					ObjectMeta:  metav1.ObjectMeta{Name: child.Name, Namespace: e.Namespace, Labels: map[string]string{discovery.LabelServiceName: child.Name}},
					AddressType: discovery.AddressTypeIPv4,
					Endpoints:   []discovery.Endpoint{{Addresses: []string{"10.1.1.3"}, Conditions: discovery.EndpointConditions{Ready: ptr.To(true)}}},
				}
				Expect(k8sClient.Create(ctx, slice)).To(Succeed())
			}
			Expect(svc.Spec.ClusterIP).To(Equal(ip))
			Expect(svc.Spec.PublishNotReadyAddresses).To(Equal(enabled))
			config := cm.Data["config.toml"]
			pod := d.Spec.Template.Spec
			c := pod.Containers[0]
			Expect(d.Spec.Template.Annotations["storage.polr.io/config-sha256"]).To(Equal(digest([]byte(config))))
			Expect(pod.Volumes[0].PersistentVolumeClaim.ReadOnly).To(BeTrue())
			options := []string{"nfsvers=3", "tcp"}
			if enabled {
				Expect(pod.InitContainers).To(HaveLen(1))
				Expect(pod.InitContainers[0].Name).To(Equal("wait-for-routing"))
				Expect(pod.InitContainers[0].VolumeMounts).To(BeEmpty())
				Expect(svc.Spec.Ports).To(HaveLen(4))
				Expect(svc.Spec.Ports[3].Port).To(Equal(int32(4045)))
				Expect(config).To(ContainSubstring("nlm_port = 4045\nstate_dir = \"/var/lib/arcticwolf\"\n\n[locks]\nnotify_name = %q", ip))
				Expect(pod.Volumes[3].PersistentVolumeClaim).To(Equal(&core.PersistentVolumeClaimVolumeSource{ClaimName: state.Name}))
				Expect(c.VolumeMounts).To(ContainElement(core.VolumeMount{Name: "state", MountPath: "/var/lib/arcticwolf"}))
				Expect(c.StartupProbe.TCPSocket.Port.IntValue()).To(Equal(2049))
				Expect(c.ReadinessProbe.TCPSocket.Port.IntValue()).To(Equal(4045))
			} else {
				options = append(options, "nolock")
				Expect(pod.InitContainers).To(BeEmpty())
				Expect(svc.Spec.Ports).To(HaveLen(3))
				Expect(config).NotTo(MatchRegexp("nlm_port|state_dir|notify_name|locks"))
				Expect(pod.Volumes).To(HaveLen(3))
				Expect(c.VolumeMounts).To(HaveLen(3))
				Expect(c.StartupProbe).To(BeNil())
				Expect(c.ReadinessProbe.TCPSocket.Port.IntValue()).To(Equal(2049))
			}
			d.Status = app.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1}
			Expect(k8sClient.Status().Update(ctx, &d)).To(Succeed())
			if enabled {
				conditions := &slice.Endpoints[0].Conditions
				conditions.Serving = ptr.To(false)
				Expect(k8sClient.Update(ctx, slice)).To(Succeed())
				Expect(reconcile()).To(Equal("EndpointPending"))
				conditions = &slice.Endpoints[0].Conditions
				conditions.Serving = ptr.To(true)
				conditions.Terminating = ptr.To(true)
				Expect(k8sClient.Update(ctx, slice)).To(Succeed())
				Expect(reconcile()).To(Equal("EndpointPending"))
				slice.Endpoints[0].Conditions.Terminating = ptr.To(false)
				Expect(k8sClient.Update(ctx, slice)).To(Succeed())
			}
			Expect(reconcile()).To(Equal("Available"))
			Expect(e.Status.Endpoint.MountOptions).To(Equal(options))
			Expect(e.Status.Endpoint.Server).To(Equal(ip))
			Expect(e.Status.HandleKeyDigest).To(Equal(keyDigest))
			Expect(e.Status.StatePVCUID).To(Equal(string(state.UID)))
			Expect(reconcile()).To(Equal("Available"))
		}

		By("withdrawing the endpoint and stopping the exporter on state loss")
		Expect(k8sClient.Delete(ctx, state)).To(Succeed())
		Expect(reconcile()).To(Equal("StatePVCDeleting"))
		Expect(k8sClient.Get(ctx, child, &d)).To(Succeed())
		Expect(d.DeletionTimestamp).NotTo(BeNil())
	})

	It("skips allocation when locking is disabled before provisioning", func() {
		e.Spec.Locking = nil
		Expect(k8sClient.Update(ctx, e)).To(Succeed())
		Expect(reconcile()).To(Equal("Initializing"))
		Expect(reconcile()).To(Equal("ExporterPending"))
		Expect(e.Status.StatePVCUID).To(BeEmpty())
		missing()
	})

	It("leaves state unallocated when the source identity changes", func() {
		e.Status.SourcePVCUID = "previous"
		Expect(k8sClient.Status().Update(ctx, e)).To(Succeed())
		Expect(reconcile()).To(Equal("SourceReplaced"))
		missing()
	})

	It("pins a pending managed claim and retains it across disable and deletion", func() {
		Expect(referencedPVCs(e)).To(ConsistOf(e.Name, key.Name))
		Expect(reconcile()).To(Equal("Initializing"))
		pvc := readState()
		Expect(e.Status.StatePVCName).To(Equal(key.Name))
		Expect(e.Status.StatePVCUID).To(Equal(string(pvc.UID)))
		Expect(pvc.OwnerReferences).To(BeEmpty())
		Expect(pvc.Labels[exportLabel]).To(Equal(string(e.UID)))
		Expect(pvc.Spec.StorageClassName).To(BeNil())
		Expect(pvc.Spec.Resources.Requests.Storage().String()).To(Equal("64Mi"))
		Expect(pvc.Spec.AccessModes).To(ConsistOf(core.ReadWriteOnce))
		Expect(*pvc.Spec.VolumeMode).To(Equal(core.PersistentVolumeFilesystem))
		Expect(reconcile()).To(Equal("Initializing"))
		Expect(readState().ResourceVersion).To(Equal(pvc.ResourceVersion))

		e.Spec.Locking.Enabled = false
		Expect(k8sClient.Update(ctx, e)).To(Succeed())
		Expect(referencedPVCs(e)).To(ConsistOf(e.Name))
		Expect(reconcile()).To(Equal("ExporterPending"))
		Expect(e.Status.StatePVCUID).To(Equal(string(pvc.UID)))
		Expect(k8sClient.Delete(ctx, e)).To(Succeed())
		Expect(readState().UID).To(Equal(pvc.UID))
	})

	It("honors the requested class and size without resizing on later changes", func() {
		e.Spec.Locking.State = &api.LockState{StorageClassName: "fast", Size: ptr.To(resource.MustParse("256Mi"))}
		Expect(k8sClient.Update(ctx, e)).To(Succeed())
		Expect(reconcile()).To(Equal("Initializing"))
		pvc := readState()
		Expect(*pvc.Spec.StorageClassName).To(Equal("fast"))
		Expect(pvc.Spec.Resources.Requests.Storage().String()).To(Equal("256Mi"))
		e.Spec.Locking.State.Size = ptr.To(resource.MustParse("1Gi"))
		Expect(k8sClient.Update(ctx, e)).To(Succeed())
		Expect(reconcile()).To(Equal("StatePVCChanged"))
		Expect(readState().ResourceVersion).To(Equal(pvc.ResourceVersion))
	})

	It("does not claim a conflicting PVC even when the name matches", func() {
		conflict := claim(key.Name)
		Expect(k8sClient.Create(ctx, conflict)).To(Succeed())
		Expect(reconcile()).To(Equal("StatePVCConflict"))
		Expect(e.Status.StatePVCUID).To(BeEmpty())
		Expect(readState().ResourceVersion).To(Equal(conflict.ResourceVersion))
	})

	It("retries a create whose status update was interrupted", func() {
		pvc := managedStatePVC(e)
		Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
		Expect(reconcile()).To(Equal("Initializing"))
		Expect(e.Status.StatePVCUID).To(Equal(string(pvc.UID)))
	})

	It("never recreates or adopts a lost claim, even with stale cached status", func() {
		stale := e.DeepCopy()
		Expect(reconcile()).To(Equal("Initializing"))
		pvc := readState()
		Expect(k8sClient.Delete(ctx, pvc)).To(Succeed())
		Expect(reconcile()).To(Equal("StatePVCDeleting"))
		// envtest has no PVC protection controller.
		pvc = readState()
		pvc.Finalizers = nil
		Expect(k8sClient.Update(ctx, pvc)).To(Succeed())
		Expect(reconcile()).To(Equal("StatePVCLost"))
		_, _, err := r.reconcileStatePVC(ctx, stale)
		Expect(err).NotTo(HaveOccurred())
		missing()
		Expect(k8sClient.Create(ctx, managedStatePVC(e))).To(Succeed())
		Expect(reconcile()).To(Equal("StatePVCReplaced"))
		Expect(e.Status.StatePVCUID).To(Equal(string(pvc.UID)))
	})

	It("waits for an existing claim, pins it without mutation and rejects switching", func() {
		key.Name = e.Name + "-recovery"
		e.Spec.Locking.State = &api.LockState{ExistingClaim: key.Name}
		Expect(k8sClient.Update(ctx, e)).To(Succeed())
		Expect(referencedPVCs(e)).To(ConsistOf(e.Name, key.Name))
		Expect(reconcile()).To(Equal("StatePVCNotFound"))
		missing()
		pvc := claim(key.Name)
		Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
		Expect(reconcile()).To(Equal("Initializing"))
		Expect(e.Status.StatePVCUID).To(Equal(string(pvc.UID)))
		Expect(readState().ResourceVersion).To(Equal(pvc.ResourceVersion))
		e.Spec.Locking.State = nil
		Expect(k8sClient.Update(ctx, e)).To(Succeed())
		Expect(reconcile()).To(Equal("StatePVCChanged"))
		Expect(e.Status.StatePVCName).To(Equal(key.Name))
		key.Name = statePVCName(e)
		missing()
	})

	DescribeTable("rejects unusable existing storage", func(mode core.PersistentVolumeMode, access core.PersistentVolumeAccessMode) {
		key.Name = e.Name + "-state"
		pvc := claim(key.Name)
		pvc.Spec.VolumeMode = &mode
		pvc.Spec.AccessModes = []core.PersistentVolumeAccessMode{access}
		Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
		e.Spec.Locking.State = &api.LockState{ExistingClaim: key.Name}
		Expect(k8sClient.Update(ctx, e)).To(Succeed())
		Expect(reconcile()).To(Equal("InvalidStatePVC"))
		Expect(e.Status.StatePVCUID).To(BeEmpty())
	},
		Entry("block", core.PersistentVolumeBlock, core.ReadWriteOnce),
		Entry("read-only", core.PersistentVolumeFilesystem, core.ReadOnlyMany),
	)
})
