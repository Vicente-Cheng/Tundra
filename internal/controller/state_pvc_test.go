package controller

import (
	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	core "k8s.io/api/core/v1"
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
		Expect(e.Status.Endpoint).To(BeNil())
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
		Expect(reconcile()).To(Equal("LockingUnsupported"))
		pvc := readState()
		Expect(e.Status.StatePVCName).To(Equal(key.Name))
		Expect(e.Status.StatePVCUID).To(Equal(string(pvc.UID)))
		Expect(pvc.OwnerReferences).To(BeEmpty())
		Expect(pvc.Labels[exportLabel]).To(Equal(string(e.UID)))
		Expect(pvc.Spec.StorageClassName).To(BeNil())
		Expect(pvc.Spec.Resources.Requests.Storage().String()).To(Equal("64Mi"))
		Expect(pvc.Spec.AccessModes).To(ConsistOf(core.ReadWriteOnce))
		Expect(*pvc.Spec.VolumeMode).To(Equal(core.PersistentVolumeFilesystem))
		Expect(reconcile()).To(Equal("LockingUnsupported"))
		Expect(readState().ResourceVersion).To(Equal(pvc.ResourceVersion))

		e.Spec.Locking.Enabled = false
		Expect(k8sClient.Update(ctx, e)).To(Succeed())
		Expect(referencedPVCs(e)).To(ConsistOf(e.Name))
		Expect(reconcile()).To(Equal("Initializing"))
		Expect(e.Status.StatePVCUID).To(Equal(string(pvc.UID)))
		Expect(k8sClient.Delete(ctx, e)).To(Succeed())
		Expect(readState().UID).To(Equal(pvc.UID))
	})

	It("honors the requested class and size without resizing on later changes", func() {
		e.Spec.Locking.State = &api.LockState{StorageClassName: "fast", Size: ptr.To(resource.MustParse("256Mi"))}
		Expect(k8sClient.Update(ctx, e)).To(Succeed())
		Expect(reconcile()).To(Equal("LockingUnsupported"))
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
		Expect(reconcile()).To(Equal("LockingUnsupported"))
		Expect(e.Status.StatePVCUID).To(Equal(string(pvc.UID)))
	})

	It("never recreates or adopts a lost claim, even with stale cached status", func() {
		stale := e.DeepCopy()
		Expect(reconcile()).To(Equal("LockingUnsupported"))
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
		Expect(reconcile()).To(Equal("LockingUnsupported"))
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
