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
		const export = "nfsexport/lock-storage"
		// Local-path provisioning may wait for the exporter Pod to schedule.
		kubectl("wait", "--for=jsonpath={.status.statePVCUID}", export, "--timeout=90s")
		name := kubectl("get", export, "-o", "jsonpath={.status.statePVCName}")
		Expect(name).NotTo(BeEmpty())
		Expect(name).NotTo(Equal("lock-source"))
		sourceUID := kubectl("get", export, "-o", "jsonpath={.status.sourcePVCUID}")
		stateUID := kubectl("get", export, "-o", "jsonpath={.status.statePVCUID}")
		Expect(stateUID).NotTo(Equal(sourceUID))
		Expect(kubectl("get", "pvc/"+name, "-o", "jsonpath={.metadata.ownerReferences}")).To(BeEmpty())
		kubectl("delete", export, "--timeout=60s")
		Expect(kubectl("get", "pvc/"+name, "-o", "jsonpath={.metadata.uid}")).To(Equal(stateUID))
		Expect(kubectl("get", "pvc/lock-source", "-o", "jsonpath={.metadata.uid}")).To(Equal(sourceUID))
	})
})
