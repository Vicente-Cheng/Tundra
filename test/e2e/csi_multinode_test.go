//go:build linux && e2e

package e2e

import (
	"time"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Replace only the node plugin on the worker that will receive the next mount.
func restartCSIPlugin(worker string) {
	GinkgoHelper()
	plugin := func() string {
		return command("", "kubectl", "-n", "kube-system", "get", "pod", "-l", "app=csi-nfs-node",
			"--field-selector=spec.nodeName="+worker, "-o", "name")
	}
	old := plugin()
	Expect(old).To(HavePrefix("pod/csi-nfs-node-"))
	command("", "kubectl", "-n", "kube-system", "delete", old, "--timeout=120s")
	Eventually(plugin, 90*time.Second, time.Second).Should(And(HavePrefix("pod/csi-nfs-node-"), Not(Equal(old))))
	command("", "kubectl", "-n", "kube-system", "wait", "--for=condition=Ready", plugin(), "--timeout=150s")
	checkRegistration(worker)
}

var _ = Describe("Multi-node NFS CSI consumers", Label("csi-kind"), Ordered, func() {
	const source, claim = "csi-shared", "shared-rwx"
	var export api.NFSExport
	var local, remote, pv, original, written string

	It("E27 shares a single RWX claim between Pods on separate workers", func() {
		original, local = inspectClaim(source, true)
		Expect(local).To(BeElementOf("tundra-worker", "tundra-worker2"))
		remote = "tundra-worker2"
		if remote == local {
			remote = "tundra-worker"
		}
		checkRegistration(local)
		checkRegistration(remote)
		createExport(source)
		kubectl("patch", "nfsexport/"+source, "--type=merge", "-p", `{"spec":{"readOnly":false}}`)
		export = readyExport(source)
		Expect(exporterNode(export)).To(Equal(local))
		pv = bindCSI(export, claim, "ReadWriteMany")
		startConsumerOn("local", claim, local)
		startConsumerOn("mover", claim, remote)
		Expect(consumerChecksum("mover", "known-file")).To(Equal(original))
		kubectl("exec", "mover", "--", "sh", "-ec",
			"dd if=/dev/urandom of=/reports/from-remote bs=4096 count=256 && sync")
		written = consumerChecksum("mover", "from-remote")
		Expect(consumerChecksum("local", "from-remote")).To(Equal(written))
	})

	It("E28 exchanges new data on the original mounts after exporter replacement", func() {
		restartPod("tundra-e2e", "storage.polr.io/export-uid="+string(export.UID))
		current := readyExport(source)
		Expect(current.Status.Endpoint).To(Equal(export.Status.Endpoint))
		Expect(current.Status.HandleKeyDigest).To(Equal(export.Status.HandleKeyDigest))
		kubectl("exec", "local", "--", "cp", "/reports/from-remote", "/reports/after-restart")
		Expect(consumerChecksum("mover", "after-restart")).To(Equal(written))
	})

	It("E29 remounts the same claim after moving a consumer to the other worker", func() {
		kubectl("delete", "pod/local", "pod/mover", "--timeout=90s")
		startConsumerOn("mover", claim, local)
		Expect(consumerChecksum("mover", "from-remote")).To(Equal(written))
		Expect(consumerChecksum("mover", "after-restart")).To(Equal(written))
	})

	It("E30 mounts again after replacing the remote CSI node plugin", func() {
		restartCSIPlugin(remote)
		startConsumerOn("fresh", claim, remote)
		Expect(consumerChecksum("fresh", "known-file")).To(Equal(original))
		kubectl("exec", "fresh", "--", "cp", "/reports/after-restart", "/reports/after-plugin")
		Expect(consumerChecksum("mover", "after-plugin")).To(Equal(written))
		kubectl("delete", "pod/fresh", "pod/mover", "--timeout=90s")
		releaseCSI(claim, pv)
		deleteExport(export)
		Expect(directChecksum(source, false)).To(Equal(original))
	})
})
