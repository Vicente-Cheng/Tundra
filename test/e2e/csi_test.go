//go:build linux && e2e

package e2e

import (
	"fmt"
	"strings"
	"time"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func checkRegistration(node string) {
	GinkgoHelper()
	Eventually(func() []string {
		return strings.Fields(kubectl("get", "csinode/"+node, "-o", "jsonpath={.spec.drivers[*].name}"))
	}, 90*time.Second, time.Second).Should(ContainElement("nfs.csi.k8s.io"))
}

func bindCSI(export api.NFSExport, claim, mode string) string {
	GinkgoHelper()
	pv := "tundra-" + string(export.UID)
	create(command("", "python3", "../../examples/nfs-csi/render.py", export.Namespace, export.Name, claim))
	kubectl("wait", "--for=jsonpath={.status.phase}=Bound", "pvc/"+claim, "--timeout=90s")
	Expect(kubectl("get", "pvc/"+claim, "-o", "jsonpath={.spec.volumeName}")).To(Equal(pv))
	Expect(kubectl("get", "pv/"+pv, "-o", "jsonpath={.spec.accessModes[0]}")).To(Equal(mode))
	Expect(kubectl("get", "pv/"+pv, "-o", "jsonpath={.spec.csi.driver}")).To(Equal("nfs.csi.k8s.io"))
	Expect(kubectl("get", "pv/"+pv, "-o", "jsonpath={.spec.persistentVolumeReclaimPolicy}")).To(Equal("Retain"))
	return pv
}

func releaseCSI(claim, pv string) {
	GinkgoHelper()
	kubectl("delete", "pvc/"+claim, "--timeout=90s")
	kubectl("wait", "--for=jsonpath={.status.phase}=Released", "pv/"+pv, "--timeout=90s")
	kubectl("delete", "pv/"+pv, "--timeout=90s")
}

func startConsumer(name, claim string) {
	GinkgoHelper()
	startConsumerOn(name, claim, "")
}

func startConsumerOn(name, claim, node string) {
	GinkgoHelper()
	selector := "{}"
	if node != "" {
		selector = fmt.Sprintf("{kubernetes.io/hostname: %s}", node)
	}
	create(fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: %s
spec:
  nodeSelector: %s
  automountServiceAccountToken: false
  terminationGracePeriodSeconds: 1
  restartPolicy: Never
  containers:
    - name: client
      image: busybox:1.37.0@sha256:adfef5f4800c15bc6e1abf1ea2c6545cf9b4584b28d35014f5b9cd9569b17cdb
      command: ["sleep", "1800"]
      volumeMounts:
        - name: data
          mountPath: /reports
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: %s
`, name, selector, claim))
	kubectl("wait", "--for=condition=Ready", "pod/"+name, "--timeout=150s")
	if node != "" {
		Expect(kubectl("get", "pod/"+name, "-o", "jsonpath={.spec.nodeName}")).To(Equal(node))
	}
}

func consumerChecksum(pod, file string) string {
	GinkgoHelper()
	return strings.Fields(kubectl("exec", pod, "--", "sha256sum", "/reports/"+file))[0]
}

var _ = Describe("Static NFS CSI volumes", Label("csi-k3s"), Ordered, func() {
	const source, claim = "csi-source", "reports-nfs"
	var export api.NFSExport
	var original, written, pv string

	It("E20 registers the NFS driver on the k3s node", func() {
		kubectl("get", "csidriver/nfs.csi.k8s.io")
		checkRegistration(kubectl("get", "nodes", "-o", "jsonpath={.items[0].metadata.name}"))
	})

	It("E21 binds a static read-only PV for a populated RWO source", func() {
		original = directChecksum(source, true)
		export = createExport(source)
		pv = bindCSI(export, claim, "ReadOnlyMany")
	})

	It("E22 reads the original data from the example Pod", func() {
		kubectl("create", "-f", "../../examples/nfs-csi/consumer.yaml")
		kubectl("wait", "--for=condition=Ready", "pod/reports-reader", "--timeout=150s")
		Expect(consumerChecksum("reports-reader", "known-file")).To(Equal(original))
	})

	It("E23 rejects writes through the read-only mount", func() {
		result := kubectl("exec", "reports-reader", "--", "sh", "-c",
			"touch /reports/forbidden 2>&1 && exit 1 || exit 0")
		Expect(result).To(ContainSubstring("Read-only file system"))
		kubectl("delete", "pod/reports-reader", "--grace-period=1")
		releaseCSI(claim, pv)
	})

	It("E24 mounts a writable export and persists new data", func() {
		kubectl("patch", "nfsexport/"+source, "--type=merge", "-p", `{"spec":{"readOnly":false}}`)
		export = readyExport(source)
		pv = bindCSI(export, claim, "ReadWriteMany")
		startConsumer("writer", claim)
		kubectl("exec", "writer", "--", "sh", "-ec",
			"dd if=/dev/urandom of=/reports/from-csi bs=4096 count=1 && sync")
		written = consumerChecksum("writer", "from-csi")
	})

	It("E25 verifies the write directly on the original PVC", func() {
		startConsumer("direct", source)
		Expect(consumerChecksum("direct", "from-csi")).To(Equal(written))
		Expect(consumerChecksum("direct", "known-file")).To(Equal(original))
		kubectl("delete", "pod/direct")
	})

	It("E26 shares the RWX claim with a second consumer", func() {
		startConsumer("peer", claim)
		Expect(consumerChecksum("peer", "from-csi")).To(Equal(written))
		kubectl("exec", "peer", "--", "touch", "/reports/from-peer")
		kubectl("exec", "writer", "--", "test", "-f", "/reports/from-peer")
	})

	It("E31 releases the CSI volume without deleting the source or its data", func() {
		kubectl("delete", "pod/writer", "pod/peer", "--timeout=90s")
		releaseCSI(claim, pv)
		deleteExport(export)
		Expect(kubectl("get", "pvc/"+source, "-o", "jsonpath={.metadata.uid}")).To(Equal(export.Status.SourcePVCUID))
		startConsumer("retained", source)
		Expect(consumerChecksum("retained", "known-file")).To(Equal(original))
		Expect(consumerChecksum("retained", "from-csi")).To(Equal(written))
		kubectl("delete", "pod/retained")
	})
})
