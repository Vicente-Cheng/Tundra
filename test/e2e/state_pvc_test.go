//go:build linux && e2e

package e2e

import (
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
		exerciseCSILocks(export, first, false)
		deleteExport(export)
		Expect(kubectl("get", "pvc/recovery", "-o", "jsonpath={.metadata.uid}")).To(Equal(export.Status.StatePVCUID))
	})

	It("E36 reclaims both locks after replacing the exporter with its managed state PVC", func() {
		_, first := inspectClaim("reclaim-data", true)
		create(`apiVersion: storage.polr.io/v1alpha1
kind: NFSExport
metadata:
  name: reclaim
spec:
  source:
    persistentVolumeClaim:
      claimName: reclaim-data
  exportPath: /data
  readOnly: false
  locking:
    enabled: true
`)
		export := readyExport("reclaim")
		Expect(export.Status.StatePVCName).To(Equal("nfs-" + string(export.UID) + "-state"))
		Expect(export.Status.StatePVCUID).NotTo(BeEmpty())
		exerciseCSILocks(export, first, true)
		deleteExport(export)
	})
})
