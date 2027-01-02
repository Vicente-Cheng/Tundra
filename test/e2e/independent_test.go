//go:build linux && e2e

package e2e

import (
	"os"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Independent NFS clients", Label("independent-kernels"), func() {
	It("E38 reclaims remote CSI locks across exporter replacements", func() {
		rounds, err := strconv.Atoi(os.Getenv("TUNDRA_RECOVERY_ROUNDS"))
		Expect(err).NotTo(HaveOccurred())
		Expect(rounds).To(BeNumerically(">", 0))
		local, remote := os.Getenv("TUNDRA_STORAGE_NODE"), os.Getenv("TUNDRA_HOLDER_NODE")
		Expect(local).NotTo(BeEmpty())
		Expect(remote).NotTo(BeEmpty())
		bootID := func(node string) string {
			checkRegistration(node)
			id := kubectl("get", "node/"+node, "-o", "jsonpath={.status.nodeInfo.bootID}")
			Expect(id).NotTo(BeEmpty())
			GinkgoWriter.Printf("Node %s boot ID %s\n", node, id)
			return id
		}
		host, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		Expect(err).NotTo(HaveOccurred())
		id := bootID(local)
		Expect(strings.TrimSpace(string(host))).To(Equal(id))
		Expect(bootID(remote)).NotTo(Equal(id))

		// Bind local-path storage before the exporter can be scheduled.
		create(`apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: shared-data
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 64Mi
`)
		startConsumerOn("seed", "shared-data", local)
		kubectl("exec", "seed", "--", "chmod", "0777", "/reports")
		kubectl("delete", "pod/seed", "--timeout=90s")
		kubectl("create", "-f", "../../examples/nfs-csi/locking.yaml")
		export := readyExport("shared-files")
		Expect(exporterNode(export)).To(Equal(local))
		name := "nfs-" + string(export.UID)
		Expect(kubectl("get", "service/"+name, "-o", "jsonpath={.spec.publishNotReadyAddresses}")).To(Equal("true"))
		Expect(kubectl("get", "deployment/"+name, "-o",
			`jsonpath={.spec.template.spec.initContainers[?(@.name=="wait-for-routing")].command[*]}`)).To(Equal("sleep 3"))
		exerciseRecovery(export, remote, local, rounds, restartExporter)
		deleteExport(export)
	})
})
