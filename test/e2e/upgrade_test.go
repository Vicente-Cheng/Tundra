//go:build linux && e2e

package e2e

import (
	"os"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Helm upgrade from v0.2.0-rc1", Label("upgrade"), func() {
	It("E37 preserves existing nolock exports until clients explicitly switch modes", func() {
		const name = "upgrade-data"
		sum := directChecksum(name, true)
		original := createExport(name)
		Expect(original.Spec.Locking).To(BeNil())
		Expect(original.Status.Endpoint.MountOptions).To(Equal([]string{"nfsvers=3", "tcp", "nolock"}))
		Expect(original.Status.HandleKeyDigest).NotTo(BeEmpty())
		path := mount(original)
		chart := os.Getenv("TUNDRA_CHART")
		checkIdentity := func(current api.NFSExport) {
			GinkgoHelper()
			Expect(current.UID).To(Equal(original.UID))
			Expect(current.Status.SourcePVCUID).To(Equal(original.Status.SourcePVCUID))
			Expect(current.Status.HandleKeyDigest).To(Equal(original.Status.HandleKeyDigest))
			Expect(current.Status.Endpoint.Server).To(Equal(original.Status.Endpoint.Server))
			Expect(current.Status.Endpoint.Share).To(Equal(original.Status.Endpoint.Share))
		}

		By("updating the CRD before Helm and reading through the original file handle")
		checkAfterRestart(path, sum, func() {
			crds := command("", "helm", "show", "crds", chart)
			command(crds, "kubectl", "apply", "-f", "-")
			command("", "helm", "upgrade", "tundra", chart, "-n", "tundra-system", "--wait", "--timeout=150s")
			command("", "kubectl", "-n", "tundra-system", "rollout", "status", "deployment/tundra", "--timeout=120s")
			// Force the new leader to observe a generation without a locking request.
			kubectl("patch", "nfsexport/"+name, "--type=merge", "-p", `{"spec":{"squash":"all"}}`)
			current := readyExport(name)
			checkIdentity(current)
			Expect(current.Spec.Locking).NotTo(BeNil())
			Expect(current.Spec.Locking.Enabled).To(BeFalse())
			Expect(current.Status.Endpoint).To(Equal(original.Status.Endpoint))
			Expect(current.Status.StatePVCUID).To(BeEmpty())
			Expect(kubectl("get", "pvc/nfs-"+string(original.UID)+"-state", "--ignore-not-found", "-o", "name")).To(BeEmpty())
		})
		command("", "sudo", "-n", "umount", path)

		By("opting in after unmounting and reading the same bytes through NLM")
		kubectl("patch", "nfsexport/"+name, "--type=merge", "-p", `{"spec":{"locking":{"enabled":true}}}`)
		locked := readyExport(name)
		checkIdentity(locked)
		Expect(locked.Status.Endpoint.MountOptions).To(Equal([]string{"nfsvers=3", "tcp"}))
		Expect(locked.Status.StatePVCUID).NotTo(BeEmpty())
		remount := mountFrom(locked, "upgrade-locked")
		Expect(checksum(remount)).To(Equal(sum))
		command("", "sudo", "-n", "umount", remount)

		By("returning to nolock and retaining the recovery PVC")
		kubectl("patch", "nfsexport/"+name, "--type=merge", "-p", `{"spec":{"locking":{"enabled":false}}}`)
		disabled := readyExport(name)
		checkIdentity(disabled)
		Expect(disabled.Status.Endpoint).To(Equal(original.Status.Endpoint))
		Expect(disabled.Status.StatePVCUID).To(Equal(locked.Status.StatePVCUID))
		deleteExport(disabled)
		Expect(kubectl("get", "pvc/"+locked.Status.StatePVCName, "-o", "jsonpath={.metadata.uid}")).To(Equal(locked.Status.StatePVCUID))
		Expect(directChecksum(name, false)).To(Equal(sum))
	})
})
