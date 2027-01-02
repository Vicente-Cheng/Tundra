//go:build linux && e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"strconv"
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
	exerciseRecovery(export, first, second, rounds, restartExporter)
}

func restartExporter(deployment string) {
	GinkgoHelper()
	kubectl("rollout", "restart", deployment)
}

func exerciseRecovery(export api.NFSExport, first, second string, rounds int, replace func(string)) {
	GinkgoHelper()
	ip := export.Status.Endpoint.Server
	pv := bindCSI(export, "shared", "ReadWriteMany")
	Expect(kubectl("get", "pv/"+pv, "-o", "jsonpath={.spec.mountOptions[*]}")).To(Equal("nfsvers=3 tcp"))
	measureIO := os.Getenv("TUNDRA_RECOVERY_ROUNDS") != ""
	config := []string{"create", "configmap", "client", "--from-file=../../ci/nlm/locks.py"}
	if measureIO {
		config = append(config, "--from-file=../../ci/recovery/io_probe.py")
	}
	kubectl(config...)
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
	probe := func(want string) (csi, host probeResult) {
		GinkgoHelper()
		start := time.Now()
		csi = recordProbe(start, kubectl("exec", "peer", "--", "python3", "/test/locks.py", want, "/data", ip))
		if direct != "" {
			start = time.Now()
			host = recordProbe(start, command("", "sudo", "-n", "timeout", "90s", "python3", "../../ci/nlm/locks.py", want, direct, ip))
		}
		return csi, host
	}
	probe("busy")
	holder := kubectl("get", "pod/holder", "-o", "jsonpath={.metadata.uid}")
	clients := 1
	if first != second {
		clients = 2
	}
	if measureIO {
		// Exclude mount setup and the initial exclusion probes.
		GinkgoWriter.Printf("NLM baseline %s\n", checkpoint(0))
	}
	guest := os.Getenv("TUNDRA_RECOVERY_GUEST")
	experiment := measureIO && os.Getenv("TUNDRA_CONNTRACK_AB") == "true"
	scoped := experiment && os.Getenv("TUNDRA_SCOPED") == "true"
	if experiment {
		Expect(guest).NotTo(BeEmpty())
		Expect(rounds).To(Equal(20))
		Expect(os.Getenv("TUNDRA_EXPORTER_IMAGE")).To(BeEmpty())
		DeferCleanup(func() {
			if scoped {
				Expect(setGuestPolicy(guest, ip, "120")).To(Equal(-1))
				GinkgoWriter.Println("Removed scoped NFS policy with guest timeout unchanged")
			} else {
				Expect(guestCommand(guest, "timeout", "120")).To(Equal("120"))
				GinkgoWriter.Println("Restored guest SYN_SENT timeout to 120 seconds")
			}
		})
	}
	for i := range rounds {
		var before *int
		if experiment {
			// Reverse the order every pair on the same VM and CSI mount.
			seconds := [...]string{"120", "5", "5", "120"}[i%4]
			if scoped {
				count := setGuestPolicy(guest, ip, seconds)
				before = &count
			} else {
				Expect(guestCommand(guest, "timeout", seconds)).To(Equal(seconds))
			}
			GinkgoWriter.Printf("E38 cycle %d NFS SYN_SENT timeout %ss\n", i+1, seconds)
		}
		start := time.Now()
		ready, grace, route := checkLockReclaim(export, clients, replace)
		route.NFTBefore = before
		reclaimed := time.Now()
		Expect(kubectl("get", "pod/holder", "-o", "jsonpath={.metadata.uid}")).To(Equal(holder))
		holderTime := time.Since(reclaimed).Round(time.Millisecond)
		csi, host := probe("busy")
		if measureIO {
			// Use the VM host network, just like the CSI node plugin.
			if guest != "" {
				route.Control = checkGuestPath(guest, ip)
			}
			io := checkpoint(i + 1)
			route.EndMS = time.Now().UnixMilli()
			line, err := json.Marshal(map[string]any{
				"cycle": i + 1, "ready": ready.Milliseconds(), "grace": grace.Milliseconds(),
				"holder": holderTime.Milliseconds(), "io": io, "route": route,
				"csi": csi, "direct": host,
			})
			Expect(err).NotTo(HaveOccurred())
			GinkgoWriter.Printf("NLM latency %s\n", line)
		}
		GinkgoWriter.Printf("NLM cycle %d/%d passed in %s (rollout+reclaim=%s holder=%s CSI=%s direct=%s)\n",
			i+1, rounds, time.Since(start).Round(time.Millisecond),
			reclaimed.Sub(start).Round(time.Millisecond), holderTime, csi.elapsed(), host.elapsed())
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

// Checkpoint through the Pod's local filesystem. A stalled NFS operation
// must finish before the next restart can begin.
func checkpoint(cycle int) json.RawMessage {
	GinkgoHelper()
	return json.RawMessage(kubectl("exec", "holder", "--", "timeout", "165", "sh", "-ec",
		`touch "/tmp/checkpoint-$1"
		until test -s "/tmp/heartbeat-$1.json"; do sleep 0.1; done
		cat "/tmp/heartbeat-$1.json"`, "sh", fmt.Sprint(cycle)))
}

type probeResult struct {
	TotalMS    int64           `json:"total"`
	Operations json.RawMessage `json:"ops"`
}

func (p probeResult) elapsed() time.Duration {
	return time.Duration(p.TotalMS) * time.Millisecond
}

func recordProbe(start time.Time, output string) probeResult {
	GinkgoHelper()
	elapsed := time.Since(start).Round(time.Millisecond)
	GinkgoWriter.Println(output)
	_, timings, found := strings.Cut(output, "NLM probe ")
	Expect(found).To(BeTrue())
	return probeResult{elapsed.Milliseconds(), json.RawMessage(timings)}
}

// The TAP trace and these window boundaries share the runner's wall clock.
// All latency measurements still use monotonic clocks.
type restartRoute struct {
	StartMS   int64           `json:"start_ms"`
	EndMS     int64           `json:"end_ms"`
	Old       string          `json:"old"`
	New       string          `json:"new"`
	NFTBefore *int            `json:"nft_before,omitempty"`
	Control   json.RawMessage `json:"control,omitempty"`
}

func guestAddress(service string) string {
	GinkgoHelper()
	ip, err := netip.ParseAddr(service)
	Expect(err).NotTo(HaveOccurred())
	Expect(ip.Is4()).To(BeTrue())
	return ip.String()
}

func setGuestPolicy(guest, service, seconds string) int {
	GinkgoHelper()
	count, err := strconv.Atoi(guestCommand(guest, "policy", guestAddress(service), seconds))
	Expect(err).NotTo(HaveOccurred())
	Expect(count >= 0).To(Equal(seconds == "5"))
	return count
}

func checkGuestPath(guest, service string) json.RawMessage {
	GinkgoHelper()
	return json.RawMessage(guestCommand(guest, guestAddress(service)))
}

// SSH forwards arguments through the remote shell. Only pass a parsed IPv4
// address or the fixed timeout experiment arguments.
func guestCommand(guest string, args ...string) string {
	GinkgoHelper()
	script, err := os.ReadFile("../../ci/recovery/guest.py")
	Expect(err).NotTo(HaveOccurred())
	ssh := []string{"15", "ssh",
		"-i", guest + "/id", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile=" + guest + "/known_hosts", "ubuntu@192.168.241.2",
		"sudo", "-n", "python3", "-"}
	return command(string(script), "timeout", append(ssh, args...)...)
}

func checkLockReclaim(export api.NFSExport, clients int, replace func(string)) (ready, grace time.Duration, route restartRoute) {
	GinkgoHelper()
	By("replacing the exporter while the CSI holder keeps both descriptors open")
	name := "nfs-" + string(export.UID)
	pod := func() string {
		return kubectl("get", "pods", "-l", "storage.polr.io/export-uid="+string(export.UID), "-o", "name")
	}
	old := pod()
	Expect(strings.Fields(old)).To(HaveLen(1))
	route.Old = kubectl("get", old, "-o", "jsonpath={.status.podIP}")
	node := exporterNode(export)
	// Record kernel notifications and reclaim attempts on the disposable VM.
	command("", "sudo", "-n", "rpcdebug", "-m", "nlm", "-s", "all")
	defer func() {
		command("", "sudo", "-n", "rpcdebug", "-m", "nlm", "-c", "all")
		GinkgoWriter.Println(command("", "sudo", "-n", "sh", "-c", "dmesg --time-format iso | grep -Ei 'lockd|nlm|nsm' | tail -60"))
	}()
	// Recreate waits for the original writer to exit before reusing its state.
	restart := time.Now()
	route.StartMS = restart.UnixMilli()
	replace("deployment/" + name)
	kubectl("rollout", "status", "deployment/"+name, "--timeout=150s")
	ready = time.Since(restart)
	replacement := pod()
	Expect(strings.Fields(replacement)).To(HaveLen(1))
	Expect(replacement).NotTo(Equal(old))
	Expect(exporterNode(export)).To(Equal(node))
	ip := kubectl("get", replacement, "-o", "jsonpath={.status.podIP}")
	route.New = ip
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
	grace = time.Since(restart)
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "locks::records") {
			GinkgoWriter.Println(line)
		}
	}
	GinkgoWriter.Println(prefix, summary)
	Expect(summary).To(Equal(fmt.Sprintf("%d of %d recorded client(s) told, 2 reclaim(s) granted, 0 refused", clients, clients)))
	return ready, grace, route
}
