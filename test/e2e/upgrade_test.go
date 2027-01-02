//go:build linux && e2e

package e2e

import (
	"os"
	"time"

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
			upgradeController()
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

func upgradeController() {
	GinkgoHelper()
	chart := os.Getenv("TUNDRA_CHART")
	crds := command("", "helm", "show", "crds", chart)
	command(crds, "kubectl", "apply", "-f", "-")
	command("", "helm", "upgrade", "tundra", chart, "-n", "tundra-system", "--wait", "--timeout=150s")
	command("", "kubectl", "-n", "tundra-system", "rollout", "status", "deployment/tundra", "--timeout=120s")
}

var _ = Describe("Helm upgrade from v0.3.0-rc2", Label("upgrade-rc2"), func() {
	It("E37b reclaims both locks when the new controller rolls out the release exporter", func() {
		const name = "upgrade-locked"
		sum, node := inspectClaim(name, true)
		create(`apiVersion: storage.polr.io/v1alpha1
kind: NFSExport
metadata:
  name: upgrade-locked
spec:
  source:
    persistentVolumeClaim:
      claimName: upgrade-locked
  exportPath: /data
  readOnly: false
  locking:
    enabled: true
`)
		export := readyExport(name)
		Expect(export.Status.StatePVCUID).NotTo(BeEmpty())
		Expect(export.Status.HandleKeyDigest).NotTo(BeEmpty())
		expected := os.Getenv("TUNDRA_EXPECTED_EXPORTER")
		Expect(expected).NotTo(BeEmpty())
		exerciseRecovery(export, node, node, 1, func(deployment string) {
			image := func() string {
				return kubectl("get", deployment, "-o",
					`jsonpath={.spec.template.spec.containers[?(@.name=="arcticwolf")].image}`)
			}
			original := image()
			Expect(original).NotTo(BeEmpty())
			Expect(original).NotTo(Equal(expected))
			By("applying the CRD and upgrading Helm without manually restarting the exporter")
			upgradeController()
			Eventually(image, 120*time.Second, time.Second).Should(Equal(expected))
			GinkgoWriter.Printf("Exporter upgrade %s -> %s\n", original, expected)
		})

		deleteExport(export)
		for claim, uid := range map[string]string{name: export.Status.SourcePVCUID, export.Status.StatePVCName: export.Status.StatePVCUID} {
			Expect(kubectl("get", "pvc/"+claim, "-o", "jsonpath={.metadata.uid}")).To(Equal(uid))
		}
		Expect(directChecksum(name, false)).To(Equal(sum))
	})
})
