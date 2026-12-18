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

var _ = Describe("ArcticWolf client policy", func() {
	It("omits the field for legacy images", func() {
		list, err := clientConfig("")
		Expect(err).NotTo(HaveOccurred())
		Expect(exportConfig(&api.NFSExport{}, list)).NotTo(ContainSubstring("clients"))
	})

	It("accepts explicit hosts, networks or a standalone wildcard", func() {
		list, err := clientConfig(`["192.0.2.1", "2001:db8::/64"]`)
		Expect(err).NotTo(HaveOccurred())
		config := exportConfig(&api.NFSExport{}, list)
		Expect(config).To(ContainSubstring(`clients = ["192.0.2.1","2001:db8::/64"]`))
		Expect(config).NotTo(ContainSubstring("insecure_ports"))
		list, err = clientConfig(`["*"]`)
		Expect(err).NotTo(HaveOccurred())
		Expect(list).To(Equal("clients = [\"*\"]\n"))
	})

	It("refuses malformed lists and ambiguous wildcards", func() {
		for _, raw := range []string{`null`, `[]`, `"*"`, `["node"]`, `["*", "10.0.0.1"]`, `["10.0.0.0/33"]`} {
			_, err := clientConfig(raw)
			Expect(err).To(HaveOccurred(), raw)
		}
	})
})

var _ = Describe("PVC export lifecycle", func() {
	It("pins the source and key, reconciles a pending claim, advertises a ready endpoint and stops on key loss", func() {
		e := &api.NFSExport{ObjectMeta: metav1.ObjectMeta{Name: "reports", Namespace: "default"}, Spec: api.NFSExportSpec{Source: api.ExportSource{PersistentVolumeClaim: api.PVCReference{ClaimName: "reports-data"}}, ExportPath: "/reports"}}
		Expect(k8sClient.Create(ctx, e)).To(Succeed())
		r := NFSExportReconciler{Client: k8sClient, Reader: k8sClient, Scheme: k8sClient.Scheme(), Image: "arcticwolf:test"}
		reconcile := func() string {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(e)})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(e), e)).To(Succeed())
			return meta.FindStatusCondition(e.Status.Conditions, "Ready").Reason
		}
		Expect(reconcile()).To(Equal("PVCNotFound"))
		pvc := &core.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "reports-data", Namespace: e.Namespace}, Spec: core.PersistentVolumeClaimSpec{AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce}, Resources: core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: resource.MustParse("1Gi")}}}}
		Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
		Expect(reconcile()).To(Equal("Initializing"))
		Expect(reconcile()).To(Equal("Initializing"))
		Expect(reconcile()).To(Equal("ExporterPending"))
		Expect(e.Status.SourcePVCUID).To(Equal(string(pvc.UID)))
		key := client.ObjectKey{Namespace: e.Namespace, Name: resourceName(e)}
		var d app.Deployment
		Expect(k8sClient.Get(ctx, key, &d)).To(Succeed())
		Expect(d.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim.ReadOnly).To(BeTrue())
		Expect(d.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim.ClaimName).To(Equal(pvc.Name))
		Expect(metav1.IsControlledBy(&d, e)).To(BeTrue())
		d.Status = app.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1}
		Expect(k8sClient.Status().Update(ctx, &d)).To(Succeed())
		Expect(reconcile()).To(Equal("EndpointPending"))
		slice := &discovery.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: "ready", Namespace: e.Namespace, Labels: map[string]string{discovery.LabelServiceName: key.Name}}, AddressType: discovery.AddressTypeIPv4, Endpoints: []discovery.Endpoint{{Addresses: []string{"10.1.1.2"}, Conditions: discovery.EndpointConditions{Ready: ptr.To(true)}}}}
		Expect(k8sClient.Create(ctx, slice)).To(Succeed())
		Expect(reconcile()).To(Equal("Available"))
		Expect(e.Status.Endpoint.Server).NotTo(BeEmpty())
		Expect(e.Status.Endpoint.Share).To(Equal("/reports"))
		Expect(e.Status.Endpoint.MountOptions).To(Equal([]string{"nfsvers=3", "tcp", "nolock"}))
		Expect(reconcile()).To(Equal("Available"))
		By("leaving a healthy deployment unchanged on repeated reconciliation")
		Expect(k8sClient.Get(ctx, key, &d)).To(Succeed())
		rv := d.ResourceVersion
		Expect(reconcile()).To(Equal("Available"))
		Expect(k8sClient.Get(ctx, key, &d)).To(Succeed())
		Expect(d.ResourceVersion).To(Equal(rv))
		By("restarting with the updated export config while keeping the same Service and key")
		before := d.DeepCopy()
		var svc core.Service
		Expect(k8sClient.Get(ctx, key, &svc)).To(Succeed())
		serverIP := svc.Spec.ClusterIP
		e.Spec.ReadOnly = ptr.To(false)
		e.Spec.Squash = "all"
		Expect(k8sClient.Update(ctx, e)).To(Succeed())
		Expect(reconcile()).To(Equal("ExporterPending"))
		Expect(k8sClient.Get(ctx, key, &d)).To(Succeed())
		Expect(d.Spec.Template.Annotations).NotTo(Equal(before.Spec.Template.Annotations))
		Expect(d.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim.ReadOnly).To(BeFalse())
		Expect(k8sClient.Get(ctx, key, &svc)).To(Succeed())
		Expect(svc.Spec.ClusterIP).To(Equal(serverIP))
		var config core.ConfigMap
		Expect(k8sClient.Get(ctx, key, &config)).To(Succeed())
		Expect(config.Data["config.toml"]).To(ContainSubstring(`squash = "all"`))

		By("rejecting in-place changes to the source or export path")
		changed := e.DeepCopy()
		changed.Spec.ExportPath = "/changed"
		Expect(k8sClient.Update(ctx, changed)).NotTo(Succeed())
		changed = e.DeepCopy()
		changed.Spec.Source.PersistentVolumeClaim.ClaimName = "another-claim"
		Expect(k8sClient.Update(ctx, changed)).NotTo(Succeed())
		var secret core.Secret
		Expect(k8sClient.Get(ctx, key, &secret)).To(Succeed())
		Expect(digest(secret.Data["handle.key"])).To(Equal(e.Status.HandleKeyDigest))
		Expect(k8sClient.Delete(ctx, &secret)).To(Succeed())
		Expect(reconcile()).To(Equal("HandleKeyLost"))
		Expect(e.Status.Endpoint).To(BeNil())
		Expect(k8sClient.Get(ctx, key, &d)).To(Succeed())
		Expect(d.DeletionTimestamp).NotTo(BeNil())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pvc), pvc)).To(Succeed())
		Expect(pvc.OwnerReferences).To(BeEmpty())

		By("detecting a claim with the same name but a different recorded UID")
		e.Status.SourcePVCUID = "uid-of-previous-claim"
		Expect(k8sClient.Status().Update(ctx, e)).To(Succeed())
		Expect(reconcile()).To(Equal("SourceReplaced"))

	})

	It("rejects a raw block claim before starting an exporter", func() {
		claim := &core.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "raw"},
			Spec: core.PersistentVolumeClaimSpec{
				VolumeMode:  ptr.To(core.PersistentVolumeBlock),
				AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
				Resources:   core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: resource.MustParse("1Gi")}},
			},
		}
		Expect(k8sClient.Create(ctx, claim)).To(Succeed())
		export := &api.NFSExport{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "raw"},
			Spec:       api.NFSExportSpec{Source: api.ExportSource{PersistentVolumeClaim: api.PVCReference{ClaimName: claim.Name}}, ExportPath: "/raw"},
		}
		Expect(k8sClient.Create(ctx, export)).To(Succeed())
		r := NFSExportReconciler{Client: k8sClient, Reader: k8sClient, Scheme: k8sClient.Scheme(), Image: "arcticwolf:test"}
		key := client.ObjectKeyFromObject(export)
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, export)).To(Succeed())
		Expect(meta.FindStatusCondition(export.Status.Conditions, "Ready").Reason).To(Equal("UnsupportedVolumeMode"))
		Expect(export.Status.Endpoint).To(BeNil())
	})
})

var _ = Describe("Unsupported locking requests", func() {
	It("never serves a nolock exporter for a locking request", func() {
		claim := &core.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "locked-data", Namespace: "default"},
			Spec: core.PersistentVolumeClaimSpec{
				AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
				Resources:   core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: resource.MustParse("1Gi")}},
			},
		}
		Expect(k8sClient.Create(ctx, claim)).To(Succeed())
		e := &api.NFSExport{
			ObjectMeta: metav1.ObjectMeta{Name: "locked", Namespace: "default"},
			Spec: api.NFSExportSpec{
				Source:     api.ExportSource{PersistentVolumeClaim: api.PVCReference{ClaimName: claim.Name}},
				ExportPath: "/locked",
				Locking:    &api.ExportLocking{Enabled: true},
			},
		}
		Expect(k8sClient.Create(ctx, e)).To(Succeed())
		key := client.ObjectKeyFromObject(e)
		r := NFSExportReconciler{Client: k8sClient, Reader: k8sClient, Scheme: k8sClient.Scheme(), Image: "arcticwolf:test"}
		reconcile := func() *metav1.Condition {
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, e)).To(Succeed())
			return meta.FindStatusCondition(e.Status.Conditions, "Ready")
		}
		ready := reconcile()
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal("LockingUnsupported"))
		Expect(e.Status.Endpoint).To(BeNil())
		var d app.Deployment
		deployment := client.ObjectKey{Namespace: e.Namespace, Name: resourceName(e)}
		err := k8sClient.Get(ctx, deployment, &d)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		e.Spec.Locking.Enabled = false
		Expect(k8sClient.Update(ctx, e)).To(Succeed())
		Expect(reconcile().Reason).To(Equal("Initializing"))
		Expect(reconcile().Reason).To(Equal("Initializing"))
		Expect(reconcile().Reason).To(Equal("ExporterPending"))
		Expect(k8sClient.Get(ctx, deployment, &d)).To(Succeed())
		Expect(d.DeletionTimestamp).To(BeNil())

		e.Spec.Locking.Enabled = true
		Expect(k8sClient.Update(ctx, e)).To(Succeed())
		Expect(reconcile().Reason).To(Equal("LockingUnsupported"))
		Expect(k8sClient.Get(ctx, deployment, &d)).To(Succeed())
		Expect(d.DeletionTimestamp).NotTo(BeNil())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
	})
})
