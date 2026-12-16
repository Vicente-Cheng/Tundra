//go:build linux && e2e

package e2e

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Enter only the worker's network namespace. The kernel creates an NFS client
// there, while the mount stays visible to the runner for I/O and cleanup.
func mountWorker(export api.NFSExport, worker string) string {
	GinkgoHelper()
	pid := command("", "docker", "inspect", "--format={{.State.Pid}}", worker)
	Expect(pid).To(MatchRegexp("^[1-9][0-9]*$"))
	return mountFrom(export, worker, "nsenter", "--target", pid, "--net", "--")
}

func exporterNode(export api.NFSExport) string {
	return kubectl("get", "pods", "-l", "storage.polr.io/export-uid="+string(export.UID),
		"-o", "jsonpath={.items[*].spec.nodeName}")
}

var _ = Describe("Multi-node RWO export", Label("kind"), Ordered, func() {
	var export api.NFSExport
	var local, remote, sum, sourceNode, claimUID string

	It("E14 schedules the exporter on the original PVC consumer's node", func() {
		sum, sourceNode = inspectClaim("shared", true)
		Expect(sourceNode).To(BeElementOf("tundra-worker", "tundra-worker2"))
		claimUID = kubectl("get", "pvc/shared", "-o", "jsonpath={.metadata.uid}")
		createExport("shared")
		kubectl("patch", "nfsexport/shared", "--type=merge", "-p", `{"spec":{"readOnly":false}}`)
		export = readyExport("shared")
		Expect(export.Status.SourcePVCUID).To(Equal(claimUID))
		Expect(exporterNode(export)).To(Equal(sourceNode))
	})

	It("E15 mounts the same Service from two worker networks", func() {
		peer := "tundra-worker2"
		if sourceNode == peer {
			peer = "tundra-worker"
		}
		local = mountWorker(export, sourceNode)
		remote = mountWorker(export, peer)
		Expect(checksum(local)).To(Equal(sum))
		Expect(checksum(remote)).To(Equal(sum))
	})

	// Both mounts are writable here. Keep the lock checks ahead of E18,
	// which switches the export to read-only.
	It("E32 limits flock exclusion to one NFS client with nolock", func() {
		Expect(export.Status.Endpoint.MountOptions).To(ContainElement("nolock"))
		command("", "python3", "nolock.py", "flock", local, remote)
	})

	It("E33 limits fcntl record locks to one NFS client with nolock", func() {
		Expect(export.Status.Endpoint.MountOptions).To(ContainElement("nolock"))
		command("", "python3", "nolock.py", "fcntl", local, remote)
	})

	It("E16 verifies concurrent 16 MiB writes from the opposite client", func() {
		// ArcticWolf uses nolock. Each client owns a separate file.
		first, second := make([]byte, 16<<20), make([]byte, 16<<20)
		_, err := rand.Read(first)
		Expect(err).NotTo(HaveOccurred())
		_, err = rand.Read(second)
		Expect(err).NotTo(HaveOccurred())
		done := make(chan error, 2)
		go func() { done <- os.WriteFile(filepath.Join(local, "first"), first, 0644) }()
		go func() { done <- os.WriteFile(filepath.Join(remote, "second"), second, 0644) }()
		err1, err2 := <-done, <-done
		Expect(err1).NotTo(HaveOccurred())
		Expect(err2).NotTo(HaveOccurred())
		for file, want := range map[string][]byte{
			filepath.Join(remote, "first"): first,
			filepath.Join(local, "second"): second,
		} {
			got, err := os.ReadFile(file)
			Expect(err).NotTo(HaveOccurred())
			Expect(sha256.Sum256(got)).To(Equal(sha256.Sum256(want)), file)
		}
	})
	It("E17 keeps writing through exporter replacement on the remote mount", func() {
		// Synchronous writes can block during replacement. Resume through the
		// same descriptor and check every acknowledged record from the peer.
		f, err := os.OpenFile(filepath.Join(remote, "journal"), os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_SYNC, 0644)
		Expect(err).NotTo(HaveOccurred())
		journal := writeThroughRestart(f, func() {
			restartPod("tundra-e2e", "storage.polr.io/export-uid="+string(export.UID))
			Expect(exporterNode(readyExport("shared"))).To(Equal(sourceNode))
		})
		data, err := os.ReadFile(filepath.Join(local, "journal"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(Equal(journal))
	})

	It("E18 keeps the export and its open handle through a Helm upgrade", func() {
		checkAfterRestart(remote, sum, func() {
			// Change the pull policy to force a rollout of the preloaded manager.
			command("", "helm", "upgrade", "tundra", os.Getenv("TUNDRA_CHART"),
				"-n", "tundra-system", "--reuse-values", "--set-string", "controller.imagePullPolicy=Never",
				"--wait", "--timeout=150s")
			command("", "kubectl", "-n", "tundra-system", "rollout", "status", "deployment/tundra", "--timeout=120s")
			// Require the new leader to reconcile a fresh generation.
			kubectl("patch", "nfsexport/shared", "--type=merge", "-p", `{"spec":{"readOnly":true}}`)
			current := readyExport("shared")
			Expect(current.UID).To(Equal(export.UID))
			Expect(current.Status.HandleKeyDigest).To(Equal(export.Status.HandleKeyDigest))
			Expect(current.Status.Endpoint).To(Equal(export.Status.Endpoint))
		})
	})

	It("E19 releases each export and preserves the original claim over three cycles", func() {
		command("", "sudo", "-n", "umount", remote)
		command("", "sudo", "-n", "umount", local)
		deleteExport(export)
		for range 3 {
			next := createExport("shared")
			Expect(next.UID).NotTo(Equal(export.UID))
			Expect(next.Status.SourcePVCUID).To(Equal(claimUID))
			Expect(exporterNode(next)).To(Equal(sourceNode))
			deleteExport(next)
			export = next
		}
		Expect(kubectl("get", "pvc/shared", "-o", "jsonpath={.metadata.uid}")).To(Equal(claimUID))
		Expect(directChecksum("shared", false)).To(Equal(sum))
	})
})

func writeThroughRestart(f *os.File, restart func()) string {
	GinkgoHelper()
	defer func() { Expect(f.Close()).To(Succeed()) }()
	_, err := f.WriteString("before\n")
	Expect(err).NotTo(HaveOccurred())

	stop := make(chan struct{})
	finished := make(chan struct{})
	var journal strings.Builder
	var writeErr error
	go func() {
		defer close(finished)
		for i := 0; ; i++ {
			entry := fmt.Sprintf("record %d\n", i)
			if _, writeErr = f.WriteString(entry); writeErr != nil {
				return
			}
			journal.WriteString(entry)
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	func() {
		defer func() {
			close(stop)
			<-finished
		}()
		restart()
	}()
	Expect(writeErr).NotTo(HaveOccurred())
	_, err = f.WriteString("recovered\n")
	Expect(err).NotTo(HaveOccurred())
	return "before\n" + journal.String() + "recovered\n"
}
