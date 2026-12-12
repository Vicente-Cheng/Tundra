//go:build linux && e2e

package e2e

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Keep the descriptor open through a restart. O_DIRECT bypasses the client's
// page cache, so the second read has to present the original NFS file handle.
func checkAfterRestart(path, want string, restart func()) {
	GinkgoHelper()
	fd, err := syscall.Open(filepath.Join(path, "known-file"), syscall.O_RDONLY|syscall.O_DIRECT, 0)
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(syscall.Close(fd)).To(Succeed()) }()
	buf, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(syscall.Munmap(buf)).To(Succeed()) }()
	check := func() {
		clear(buf)
		n, err := syscall.Pread(fd, buf, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(Equal(len(buf)))
		Expect(fmt.Sprintf("%x", sha256.Sum256(buf))).To(Equal(want))
	}
	check()
	restart()
	check()
}

func restartPod(namespace, selector string) {
	GinkgoHelper()
	args := []string{"-n", namespace, "get", "pods", "-l", selector, "-o", "jsonpath={.items[*].metadata.uid}"}
	old := command("", "kubectl", args...)
	Expect(old).NotTo(BeEmpty())
	command("", "kubectl", "-n", namespace, "delete", "pod", "-l", selector, "--timeout=120s")
	Eventually(func() string { return command("", "kubectl", args...) },
		90*time.Second, time.Second).Should(And(Not(BeEmpty()), Not(Equal(old))))
	command("", "kubectl", "-n", namespace, "wait", "--for=condition=Ready", "pod", "-l", selector, "--timeout=150s")
}
