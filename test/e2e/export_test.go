//go:build linux && e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
)

func TestNFS(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "ArcticWolf NFSv3")
}

func command(input, name string, args ...string) string {
	GinkgoHelper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(input)
	cmd.Stderr = GinkgoWriter
	out, err := cmd.Output()
	Expect(err).NotTo(HaveOccurred(), "%s %v", name, args)
	return strings.TrimSpace(string(out))
}

func kubectl(args ...string) string {
	GinkgoHelper()
	return command("", "kubectl", append([]string{"-n", "tundra-e2e"}, args...)...)
}

func create(manifest string) {
	GinkgoHelper()
	command(manifest, "kubectl", "-n", "tundra-e2e", "create", "-f", "-")
}

// Mount the PVC directly in a new Pod before and after its NFS export.
func directChecksum(claim string, seed bool) string {
	GinkgoHelper()
	sum, _ := inspectClaim(claim, seed)
	return sum
}

func inspectClaim(claim string, seed bool) (string, string) {
	GinkgoHelper()
	if seed {
		create(fmt.Sprintf(`apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: %s
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 64Mi
`, claim))
	}
	create(fmt.Sprintf(`apiVersion: v1
kind: Pod
metadata:
  name: inspector
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  containers:
  - name: inspector
    image: busybox:1.37.0
    command: ["sleep", "600"]
    volumeMounts:
    - name: source
      mountPath: /data
  volumes:
  - name: source
    persistentVolumeClaim:
      claimName: %s
`, claim))
	kubectl("wait", "--for=condition=Ready", "pod/inspector", "--timeout=150s")
	if seed {
		kubectl("exec", "inspector", "--", "sh", "-ec",
			"chmod 0777 /data && dd if=/dev/urandom of=/data/known-file bs=4096 count=1 && chmod 0644 /data/known-file")
	}
	node := kubectl("get", "pod/inspector", "-o", "jsonpath={.spec.nodeName}")
	sum := strings.Fields(kubectl("exec", "inspector", "--", "sha256sum", "/data/known-file"))[0]
	kubectl("delete", "pod/inspector", "--wait", "--grace-period=1")
	return sum, node
}

func readyExport(name string) api.NFSExport {
	GinkgoHelper()
	var export api.NFSExport
	Eventually(func() bool {
		var current api.NFSExport
		data := kubectl("get", "nfsexport", name, "-o", "json")
		Expect(json.Unmarshal([]byte(data), &current)).To(Succeed())
		export = current
		return current.Status.ObservedGeneration == current.Generation &&
			meta.IsStatusConditionTrue(current.Status.Conditions, "Ready") && current.Status.Endpoint != nil
	}, 4*time.Minute, 2*time.Second).Should(BeTrue())
	return export
}

func createExport(name string) api.NFSExport {
	create(fmt.Sprintf(`apiVersion: storage.polr.io/v1alpha1
kind: NFSExport
metadata:
  name: %[1]s
spec:
  source:
    persistentVolumeClaim:
      claimName: %[1]s
  exportPath: /data
`, name))
	return readyExport(name)
}

func mount(export api.NFSExport) string {
	return mountFrom(export, export.Name)
}

func mountFrom(export api.NFSExport, name string, prefix ...string) string {
	GinkgoHelper()
	path := filepath.Join(os.Getenv("TUNDRA_MOUNT_ROOT"), name)
	Expect(os.Mkdir(path, 0755)).To(Succeed())
	ep := export.Status.Endpoint
	options := "rw," + strings.Join(ep.MountOptions, ",")
	args := append([]string{"-n"}, prefix...)
	args = append(args, "mount", "-t", "nfs", "-o", options, ep.Server+":"+ep.Share, path)
	command("", "sudo", args...)
	return path
}

func checksum(path string) string {
	data, err := os.ReadFile(filepath.Join(path, "known-file"))
	Expect(err).NotTo(HaveOccurred())
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

var _ = BeforeSuite(func() {
	Expect(os.Getenv("TUNDRA_MOUNT_ROOT")).NotTo(BeEmpty(), "Run make test-e2e on a disposable Linux host")
})

var _ = Describe("Existing PVC", Label("k3s"), Ordered, func() {
	var reports api.NFSExport
	var path, sum, claimUID string

	It("E01 publishes a ready endpoint for a populated PVC", func() {
		sum = directChecksum("reports", true)
		claimUID = kubectl("get", "pvc/reports", "-o", "jsonpath={.metadata.uid}")
		reports = createExport("reports")
		Expect(reports.Status.SourcePVCUID).To(Equal(claimUID))
	})
	It("E02 mounts the advertised NFS endpoint", func() {
		path = mount(reports)
	})
	It("E03 reads the original bytes", func() {
		Expect(checksum(path)).To(Equal(sum))
	})
	It("E04 rejects writes from an rw client on a default read-only export", func() {
		err := os.Mkdir(filepath.Join(path, "forbidden"), 0755)
		Expect(errors.Is(err, syscall.EROFS)).To(BeTrue(), "mkdir returned %v", err)
	})

	It("E05 allows create, read and delete after enabling writes", func() {
		kubectl("patch", "nfsexport/reports", "--type=merge", "-p", `{"spec":{"readOnly":false}}`)
		reports = readyExport("reports")
		file := filepath.Join(path, "writable")
		Expect(os.WriteFile(file, []byte("test"), 0644)).To(Succeed())
		data, err := os.ReadFile(file)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(Equal("test"))
		Expect(os.Remove(file)).To(Succeed())
	})
	It("E06 squashes root while preserving the ordinary client UID", func() {
		rootFile := filepath.Join(path, "from-root")
		command("", "sudo", "-n", "touch", rootFile)
		Expect(command("", "stat", "-c", "%u", rootFile)).To(Equal("65534"))
		userFile := filepath.Join(path, "from-user")
		Expect(os.WriteFile(userFile, nil, 0644)).To(Succeed())
		Expect(command("", "stat", "-c", "%u", userFile)).To(Equal(fmt.Sprint(os.Getuid())))
	})
	It("E07 maps ordinary users to the anonymous UID with all squash", func() {
		kubectl("patch", "nfsexport/reports", "--type=merge", "-p", `{"spec":{"squash":"all"}}`)
		reports = readyExport("reports")
		userFile := filepath.Join(path, "anonymous")
		Expect(os.WriteFile(userFile, nil, 0644)).To(Succeed())
		Expect(command("", "stat", "-c", "%u", userFile)).To(Equal("65534"))
	})
	It("E08 keeps two PVCs separate at the same advertised path", func() {
		otherSum := directChecksum("other", true)
		otherPath := mount(createExport("other"))
		Expect(otherSum).NotTo(Equal(sum))
		Expect(checksum(otherPath)).To(Equal(otherSum))
		Expect(checksum(path)).To(Equal(sum))
		command("", "sudo", "-n", "umount", otherPath)
	})

	It("E09 reuses the original file handle after exporter replacement", func() {
		checkAfterRestart(path, sum, func() {
			restartPod("tundra-e2e", "storage.polr.io/export-uid="+string(reports.UID))
			current := readyExport("reports")
			Expect(current.Status.Endpoint.Server).To(Equal(reports.Status.Endpoint.Server))
		})
	})
	It("E10 keeps the mount usable through manager replacement", func() {
		checkAfterRestart(path, sum, func() {
			restartPod("tundra-system", "app.kubernetes.io/instance=tundra")
		})
	})
	It("E11 collects the exporter's resources after export deletion", func() {
		command("", "sudo", "-n", "umount", path)
		deleteExport(reports)
	})
	It("E12 reads the original PVC from a fresh Pod after cleanup", func() {
		Expect(kubectl("get", "pvc/reports", "-o", "jsonpath={.metadata.uid}")).To(Equal(claimUID))
		Expect(directChecksum("reports", false)).To(Equal(sum))
	})
	It("E13 retains the CRD, the other export and the data on uninstall", func() {
		command("", "helm", "uninstall", "tundra", "-n", "tundra-system", "--wait")
		kubectl("get", "crd/nfsexports.storage.polr.io")
		kubectl("get", "nfsexport/other")
		Expect(directChecksum("reports", false)).To(Equal(sum))
	})
})

func deleteExport(export api.NFSExport) {
	GinkgoHelper()
	kubectl("delete", "nfsexport/"+export.Name)
	Eventually(func() string {
		return kubectl("get", "deploy,svc,cm,secret,pod", "-l", "storage.polr.io/export-uid="+string(export.UID), "-o", "name")
	}, 2*time.Minute, 2*time.Second).Should(BeEmpty())
}
