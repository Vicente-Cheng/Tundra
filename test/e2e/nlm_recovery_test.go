//go:build linux && e2e

package e2e

import (
	"fmt"
	"os"
	"strings"
	"time"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The holder opens each file once and never retries a lock. Its process and
// both CSI mounts stay in place until all exclusion checks have passed.
func exerciseCSILocks(export api.NFSExport, first string, restart bool) {
	GinkgoHelper()
	second := first
	if os.Getenv("TUNDRA_CLUSTER") == "kind" {
		second = "tundra-worker2"
		if first == second {
			second = "tundra-worker"
		}
	}
	rounds := 0
	if restart {
		rounds = 1
	}
	exerciseRecovery(export, first, second, rounds)
}

func exerciseRecovery(export api.NFSExport, first, second string, rounds int) {
	GinkgoHelper()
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

	var direct string
	if rounds > 0 {
		if os.Getenv("TUNDRA_CLUSTER") != "kind" {
			direct = mount(export)
		} else {
			direct = mountWorker(export, second)
		}
	}
	probe := func(want string) (csiTime, directTime time.Duration) {
		GinkgoHelper()
		start := time.Now()
		GinkgoWriter.Println(kubectl("exec", "peer", "--", "python3", "/test/locks.py", want, "/data", ip))
		csiTime = time.Since(start).Round(time.Millisecond)
		if direct != "" {
			start = time.Now()
			GinkgoWriter.Println(command("", "sudo", "-n", "timeout", "90s", "python3", "../../ci/nlm/locks.py", want, direct, ip))
			directTime = time.Since(start).Round(time.Millisecond)
		}
		return csiTime, directTime
	}
	probe("busy")
	holder := kubectl("get", "pod/holder", "-o", "jsonpath={.metadata.uid}")
	clients := 1
	if first != second {
		clients = 2
	}
	for i := range rounds {
		start := time.Now()
		checkLockReclaim(export, clients)
		reclaimed := time.Now()
		Expect(kubectl("get", "pod/holder", "-o", "jsonpath={.metadata.uid}")).To(Equal(holder))
		holderTime := time.Since(reclaimed).Round(time.Millisecond)
		csiTime, directTime := probe("busy")
		GinkgoWriter.Printf("NLM cycle %d/%d passed in %s (rollout+reclaim=%s holder=%s CSI=%s direct=%s)\n",
			i+1, rounds, time.Since(start).Round(time.Millisecond),
			reclaimed.Sub(start).Round(time.Millisecond), holderTime, csiTime, directTime)
	}
	kubectl("exec", "holder", "--", "touch", "/tmp/release")
	waitMarker("released")
	probe("free")
	GinkgoWriter.Println("NLM release verified by all probes")
	if direct != "" {
		command("", "sudo", "-n", "umount", direct)
		Expect(os.Remove(direct)).To(Succeed())
	}
	kubectl("delete", "pod/holder", "pod/peer", "--timeout=90s")
	kubectl("delete", "configmap/client")
	releaseCSI("shared", pv)
}

func checkLockReclaim(export api.NFSExport, clients int) {
	GinkgoHelper()
	By("replacing the exporter while the CSI holder keeps both descriptors open")
	name := "nfs-" + string(export.UID)
	pod := func() string {
		return kubectl("get", "pods", "-l", "storage.polr.io/export-uid="+string(export.UID), "-o", "name")
	}
	old := pod()
	Expect(strings.Fields(old)).To(HaveLen(1))
	node := exporterNode(export)
	// Record kernel notifications and reclaim attempts on the disposable VM.
	command("", "sudo", "-n", "rpcdebug", "-m", "nlm", "-s", "all")
	defer func() {
		command("", "sudo", "-n", "rpcdebug", "-m", "nlm", "-c", "all")
		GinkgoWriter.Println(command("", "sudo", "-n", "sh", "-c", "dmesg --time-format iso | grep -Ei 'lockd|nlm|nsm' | tail -60"))
	}()
	// Recreate waits for the original writer to exit before reusing its state.
	kubectl("rollout", "restart", "deployment/"+name)
	kubectl("rollout", "status", "deployment/"+name, "--timeout=150s")
	replacement := pod()
	Expect(strings.Fields(replacement)).To(HaveLen(1))
	Expect(replacement).NotTo(Equal(old))
	Expect(exporterNode(export)).To(Equal(node))
	ip := kubectl("get", replacement, "-o", "jsonpath={.status.podIP}")
	GinkgoWriter.Printf("Exporter %s replaced by %s on %s (Pod IP %s, Service %s)\n",
		old, replacement, node, ip, export.Status.Endpoint.Server)

	current := readyExport(export.Name)
	Expect(current.UID).To(Equal(export.UID))
	Expect(current.Status.Endpoint).To(Equal(export.Status.Endpoint))
	Expect(current.Status.SourcePVCUID).To(Equal(export.Status.SourcePVCUID))
	Expect(current.Status.StatePVCName).To(Equal(export.Status.StatePVCName))
	Expect(current.Status.StatePVCUID).To(Equal(export.Status.StatePVCUID))
	Expect(current.Status.HandleKeyDigest).To(Equal(export.Status.HandleKeyDigest))

	// Wait out grace so a temporary denial cannot pass the test.
	By("checking ArcticWolf's reclaim counts at the end of the grace period")
	const prefix = "Locks: the grace period is over:"
	var summary, logs string
	Eventually(func() string {
		logs = kubectl("logs", replacement, "-c", "arcticwolf")
		for _, line := range strings.Split(logs, "\n") {
			if _, counts, ok := strings.Cut(line, prefix); ok {
				summary = strings.TrimSpace(counts)
				return summary
			}
		}
		return ""
	}, 60*time.Second, 2*time.Second).ShouldNot(BeEmpty())
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "locks::records") {
			GinkgoWriter.Println(line)
		}
	}
	GinkgoWriter.Println(prefix, summary)
	Expect(summary).To(Equal(fmt.Sprintf("%d of %d recorded client(s) told, 2 reclaim(s) granted, 0 refused", clients, clients)))
}
