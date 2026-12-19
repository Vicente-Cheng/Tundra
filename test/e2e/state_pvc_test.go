//go:build linux && e2e

package e2e

import (
	"os"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Lock recovery storage", Label("state-pvc"), func() {
	It("E34 creates a dedicated state PVC and retains both claims after export deletion", func() {
		create(`apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: lock-source
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 64Mi
---
apiVersion: storage.polr.io/v1alpha1
kind: NFSExport
metadata:
  name: lock-storage
spec:
  source:
    persistentVolumeClaim:
      claimName: lock-source
  exportPath: /data
  locking:
    enabled: true
`)
		export := readyExport("lock-storage")
		name := export.Status.StatePVCName
		Expect(name).NotTo(BeEmpty())
		Expect(name).NotTo(Equal("lock-source"))
		Expect(export.Status.StatePVCUID).NotTo(Equal(export.Status.SourcePVCUID))
		Expect(kubectl("get", "pvc/"+name, "-o", "jsonpath={.metadata.ownerReferences}")).To(BeEmpty())
		Expect(kubectl("get", "pvc/"+name, "-o", "jsonpath={.status.phase}")).To(Equal("Bound"))
		Expect(export.Status.Endpoint.MountOptions).To(Equal([]string{"nfsvers=3", "tcp"}))

		By("removing the NLM Service port and restoring nolock on disable")
		kubectl("patch", "nfsexport/lock-storage", "--type=merge", "-p", `{"spec":{"locking":{"enabled":false}}}`)
		disabled := readyExport(export.Name)
		Expect(disabled.Status.Endpoint.MountOptions).To(Equal([]string{"nfsvers=3", "tcp", "nolock"}))
		Expect(disabled.Status.Endpoint.Server).To(Equal(export.Status.Endpoint.Server))
		Expect(disabled.Status.StatePVCUID).To(Equal(export.Status.StatePVCUID))
		Expect(kubectl("get", "svc/nfs-"+string(export.UID), "-o", "jsonpath={.spec.ports[*].port}")).To(Equal("111 2049 20048"))
		deleteExport(disabled)
		Expect(kubectl("get", "pvc/"+name, "-o", "jsonpath={.metadata.uid}")).To(Equal(export.Status.StatePVCUID))
		Expect(kubectl("get", "pvc/lock-source", "-o", "jsonpath={.metadata.uid}")).To(Equal(export.Status.SourcePVCUID))
	})

	It("E35 excludes competing flock and fcntl locks through the static CSI volume", func() {
		_, first := inspectClaim("lock-data", true)
		second := first
		if os.Getenv("TUNDRA_CLUSTER") == "kind" {
			second = "tundra-worker2"
			if first == second {
				second = "tundra-worker"
			}
		}
		create(`apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: recovery
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 64Mi
---
apiVersion: storage.polr.io/v1alpha1
kind: NFSExport
metadata:
  name: locked
spec:
  source:
    persistentVolumeClaim:
      claimName: lock-data
  exportPath: /data
  readOnly: false
  locking:
    enabled: true
    state:
      existingClaim: recovery
`)
		export := readyExport("locked")
		Expect(export.Status.StatePVCName).To(Equal("recovery"))
		ip := export.Status.Endpoint.Server
		pv := bindCSI(export, "shared", "ReadWriteMany")
		Expect(kubectl("get", "pv/"+pv, "-o", "jsonpath={.spec.mountOptions[*]}")).To(Equal("nfsvers=3 tcp"))
		kubectl("create", "configmap", "client", "--from-file=../../ci/nlm/locks.py")
		template, err := os.ReadFile("../../ci/nlm/client.yaml")
		Expect(err).NotTo(HaveOccurred())
		for role, node := range map[string]string{"holder": first, "peer": second} {
			create(strings.NewReplacer("CLIENT_NAME", role, "WORKER_NAME", node, "CLUSTER_IP", ip).Replace(string(template)))
		}
		kubectl("wait", "--for=condition=Ready", "pod/holder", "pod/peer", "--timeout=150s")
		waitMarker := func(marker string) {
			kubectl("exec", "holder", "--", "timeout", "90", "sh", "-c", "until test -e /tmp/"+marker+"; do sleep 1; done")
		}
		waitMarker("held")
		kubectl("exec", "peer", "--", "python3", "/test/locks.py", "busy", "/data", ip)
		kubectl("exec", "holder", "--", "touch", "/tmp/release")
		waitMarker("released")
		kubectl("exec", "peer", "--", "python3", "/test/locks.py", "free", "/data", ip)
		kubectl("delete", "pod/holder", "pod/peer", "--timeout=90s")
		releaseCSI("shared", pv)
		deleteExport(export)
		Expect(kubectl("get", "pvc/recovery", "-o", "jsonpath={.metadata.uid}")).To(Equal(export.Status.StatePVCUID))
	})
})
