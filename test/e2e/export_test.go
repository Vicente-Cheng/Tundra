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
	if seed {
		create(fmt.Sprintf(`apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: %s
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: local-path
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
	sum := strings.Fields(kubectl("exec", "inspector", "--", "sha256sum", "/data/known-file"))[0]
	kubectl("delete", "pod/inspector", "--wait", "--grace-period=1")
	return sum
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
	GinkgoHelper()
	path := filepath.Join(os.Getenv("TUNDRA_MOUNT_ROOT"), export.Name)
	Expect(os.Mkdir(path, 0755)).To(Succeed())
	ep := export.Status.Endpoint
	options := "rw," + strings.Join(ep.MountOptions, ",")
	command("", "sudo", "-n", "mount", "-t", "nfs", "-o", options, ep.Server+":"+ep.Share, path)
	return path
}

func checksum(path string) string {
	data, err := os.ReadFile(filepath.Join(path, "known-file"))
	Expect(err).NotTo(HaveOccurred())
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

var _ = Describe("Existing PVC", Ordered, func() {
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
})
