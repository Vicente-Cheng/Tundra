package controller

import (
	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func standardExport(name string) *api.NFSExport {
	return &api.NFSExport{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", GenerateName: name + "-"},
		Spec: api.NFSExportSpec{
			Source:     api.ExportSource{PersistentVolumeClaim: api.PVCReference{ClaimName: name}},
			ExportPath: "/data", HAMode: "Standard", Locking: &api.ExportLocking{Enabled: true},
		},
	}
}

var _ = Describe("Standard HA admission", func() {
	It("defaults to Disabled and rejects conversion of existing Deployments", func() {
		e := standardExport("legacy")
		e.Spec.HAMode = ""
		Expect(k8sClient.Create(ctx, e)).To(Succeed())
		Expect(e.Spec.HAMode).To(Equal("Disabled"))
		e.Spec.HAMode = "Standard"
		Expect(apierrors.IsInvalid(k8sClient.Update(ctx, e))).To(BeTrue())
	})
	It("allows fast detection only on a new Standard HA export", func() {
		e := standardExport("fast")
		e.Spec.HAMode = ""
		e.Spec.FastFailureDetection = true
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, e, client.DryRunAll))).To(BeTrue())
		for _, enabled := range []bool{false, true} {
			e = standardExport("fast")
			e.Spec.FastFailureDetection = enabled
			Expect(k8sClient.Create(ctx, e)).To(Succeed())
			Expect(e.Spec.FastFailureDetection).To(Equal(enabled))
			e.Spec.FastFailureDetection = !enabled
			Expect(apierrors.IsInvalid(k8sClient.Update(ctx, e))).To(BeTrue())
		}
	})
	It("requires locking and rejects unknown modes and downgrade", func() {
		e := standardExport("standard")
		e.Spec.Locking = nil
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, e, client.DryRunAll))).To(BeTrue())
		e = standardExport("standard")
		e.Spec.HAMode = "Automatic"
		Expect(apierrors.IsInvalid(k8sClient.Create(ctx, e, client.DryRunAll))).To(BeTrue())
		e = standardExport("standard")
		Expect(k8sClient.Create(ctx, e)).To(Succeed())
		e.Spec.HAMode = ""
		Expect(apierrors.IsInvalid(k8sClient.Update(ctx, e))).To(BeTrue())
	})
})
