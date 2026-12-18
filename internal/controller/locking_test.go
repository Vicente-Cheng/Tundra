package controller

import (
	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("NFSExport locking API", func() {
	// Use raw objects to distinguish API defaults from Go zero values.
	admit := func(locking map[string]any, service string) (*unstructured.Unstructured, error) {
		spec := map[string]any{
			"source":     map[string]any{"persistentVolumeClaim": map[string]any{"claimName": "data"}},
			"exportPath": "/data",
		}
		if locking != nil {
			spec["locking"] = locking
		}
		if service != "" {
			spec["service"] = map[string]any{"type": service}
		}
		e := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": api.GroupVersion.String(), "kind": "NFSExport",
			"metadata": map[string]any{"namespace": "default", "name": "locking"},
			"spec":     spec,
		}}
		err := k8sClient.Create(ctx, e, client.DryRunAll)
		return e, err
	}

	It("defaults omitted and empty locking settings to disabled", func() {
		for _, locking := range []map[string]any{nil, {}, {"enabled": false}} {
			e, err := admit(locking, "LoadBalancer")
			Expect(err).NotTo(HaveOccurred())
			got, found, err := unstructured.NestedMap(e.Object, "spec", "locking")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(got).To(Equal(map[string]any{"enabled": false}))
		}
	})

	It("accepts a managed state claim with default or explicit storage", func() {
		for _, state := range []map[string]any{nil, {}, {"storageClassName": "fast.ssd", "size": "128Mi"}} {
			locking := map[string]any{"enabled": true}
			if state != nil {
				locking["state"] = state
			}
			e, err := admit(locking, "")
			Expect(err).NotTo(HaveOccurred())
			var export api.NFSExport
			Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(e.Object, &export)).To(Succeed())
			Expect(export.Spec.Locking.Enabled).To(BeTrue())
			size := export.Spec.Locking.State.ManagedSize()
			if state["size"] == nil {
				Expect(size.String()).To(Equal("64Mi"))
			} else {
				Expect(export.Spec.Locking.State.StorageClassName).To(Equal("fast.ssd"))
				Expect(size.String()).To(Equal("128Mi"))
			}
		}
	})

	It("keeps an existing state claim free of provisioning defaults", func() {
		state := map[string]any{"existingClaim": "data.nlm"}
		e, err := admit(map[string]any{"enabled": true, "state": state}, "ClusterIP")
		Expect(err).NotTo(HaveOccurred())
		got, found, err := unstructured.NestedMap(e.Object, "spec", "locking", "state")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(got).To(Equal(state))
	})

	It("rejects locking on a LoadBalancer", func() {
		_, err := admit(map[string]any{"enabled": true}, "LoadBalancer")
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("locking requires a ClusterIP service"))
	})

	DescribeTable("rejects invalid state storage", func(state map[string]any) {
		_, err := admit(map[string]any{"enabled": true, "state": state}, "")
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "unexpected admission result: %v", err)
	},
		Entry("source PVC", map[string]any{"existingClaim": "data"}),
		Entry("existing claim with size", map[string]any{"existingClaim": "locks", "size": "64Mi"}),
		Entry("existing claim with class", map[string]any{"existingClaim": "locks", "storageClassName": "fast"}),
		Entry("empty claim", map[string]any{"existingClaim": ""}),
		Entry("cross-namespace claim", map[string]any{"existingClaim": "other/locks"}),
		Entry("invalid class", map[string]any{"storageClassName": "bad..class"}),
		Entry("malformed size", map[string]any{"size": "lots"}),
		Entry("zero size", map[string]any{"size": int64(0)}),
		Entry("negative size", map[string]any{"size": "-1Mi"}),
	)
})
