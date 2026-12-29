"""Managed exports and CSI clients for the disposable three-kernel lab."""

import json
import os
from pathlib import Path
import subprocess
import time

import yaml

from policy import Binding, CLIENT

LAB = "tundra-lab"
OTHER = "tundra-other"
B = "192.168.241.3"


def run(*args, data=None, timeout=90):
    return subprocess.check_output(args, input=data, text=True, timeout=timeout).strip()


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def wait(read, timeout=90, interval=1):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = read()
        if result:
            return result
        time.sleep(interval)
    raise TimeoutError(f"waiting for {read}")


def rpc_port():
    rows = run("rpcinfo", "-p").splitlines()
    ports = [int(fields[3]) for row in rows if (fields := row.split())[:3] == ["100021", "4", "tcp"]]
    if not ports:
        return None
    port, = ports
    return port


def preserve_source(binding, node):
    # B's traffic crosses the runner's bridge on the way to A. C is always
    # the callback destination, including after B takes over the export.
    pod = binding.pod
    if node == "server-a":
        for src, dst in ((B, pod), (pod, B)):
            run("sudo", "iptables", "-w", "-t", "nat", "-I", "POSTROUTING", "1",
                "-p", "tcp", "-s", src, "-d", dst, "-j", "ACCEPT")
    lab = Path(os.environ["TUNDRA_LAB"])
    host = {"server-a": "192.168.241.2", "server-b": B}[node]
    run("ssh", "-i", str(lab / "id"), "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
        "-o", f"UserKnownHostsFile={lab}/known_hosts", f"ubuntu@{host}",
        "command -v iptables >/dev/null || sudo apt-get install -y -qq iptables\n"
        f"sudo iptables -w -t nat -I POSTROUTING 1 -p tcp -s {pod} -d {CLIENT} -j ACCEPT")


class Export:
    def __init__(self, namespace, node="server-a", driver=None):
        self.driver = driver
        self.ns = namespace
        self.k = ["kubectl", "-n", namespace]
        if namespace == OTHER:
            self.local_storage(node)
        self.create({"apiVersion": "storage.polr.io/v1alpha1", "kind": "NFSExport",
                     "metadata": {"name": "shared-files"},
                     "spec": {**({"haMode": "Standard", "fastFailureDetection": driver.fast} if driver else {}),
                              "source": {"persistentVolumeClaim": {"claimName": "data"}},
                              "exportPath": "/data", "readOnly": False,
                              "locking": {"enabled": True, "state": {"existingClaim": "state"}}}})
        if driver:
            driver.start(self)
        self.ready()
        export = self.get("nfsexport/shared-files")
        self.uid = export["metadata"]["uid"]
        self.address = export["status"]["endpoint"]["server"]
        if not driver:
            self.server = "deploy/nfs-" + self.uid
        self.refresh(node)
        manifest = run("python3", "examples/nfs-csi/render.py", self.ns, "shared-files", "shared")
        run(*self.k, "create", "-f", "-", data=manifest)
        run(*self.k, "create", "configmap", "client", "--from-file=ci/nlm/locks.py",
            "--from-file=ci/recovery/io_probe.py", "--from-file=ci/granted/client.py")

    def ready(self):
        run(*self.k, "wait", "--for=condition=Ready", "nfsexport/shared-files", "--timeout=240s", timeout=250)

    def get(self, *args):
        return json.loads(run(*self.k, "get", *args, "-o", "json"))

    def create(self, obj):
        run(*self.k, "create", "-f", "-", data=json.dumps(obj))

    def local_storage(self, node):
        for item in yaml.safe_load_all(Path("ci/nlm/server.yaml").read_text()):
            if item["kind"] == "PersistentVolumeClaim":
                self.create(item)
        # Bind both local-path claims on the selected node before reconciling the second export.
        self.create({"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "seed"},
                     "spec": {"nodeSelector": {"kubernetes.io/hostname": node},
                              "restartPolicy": "Never", "automountServiceAccountToken": False,
                              "containers": [{"name": "seed", "command": ["chmod", "0777", "/data"],
                                              "image": yaml.safe_load(Path("ci/nlm/client.yaml").read_text())
                                              ["spec"]["containers"][0]["image"],
                                              "volumeMounts": [{"name": n, "mountPath": "/" + n}
                                                               for n in ("data", "state")]}],
                              "volumes": [{"name": n, "persistentVolumeClaim": {"claimName": n}}
                                          for n in ("data", "state")]}})
        run(*self.k, "wait", "--for=jsonpath={.status.phase}=Succeeded", "pod/seed",
            "--timeout=150s", timeout=160)
        run(*self.k, "delete", "pod/seed")

    def snapshot(self):
        service = self.get(f"svc/nfs-{self.uid}")
        require(service["spec"]["clusterIP"] == self.address, "Service identity changed")
        pod, = self.get("pods", "-l", f"storage.polr.io/export-uid={self.uid}")["items"]
        status, = pod["status"]["containerStatuses"]
        require(status["ready"] and not status["restartCount"] and not pod["metadata"].get("deletionTimestamp"),
                "unstable exporter")
        require(pod["spec"]["containers"][0]["image"] == os.environ["TUNDRA_EXPORTER_IMAGE"],
                "unexpected exporter digest")
        binding = Binding(pod["metadata"]["uid"], pod["status"]["podIP"], self.address)
        return binding, pod["spec"]["nodeName"]

    def refresh(self, node):
        binding, actual = self.snapshot()
        require(actual == node, f"expected {node}, got {actual}")
        if hasattr(self, "binding"):
            require(self.binding.uid != binding.uid and self.binding.pod != binding.pod,
                    "replacement must exercise a new Pod UID and IP")
        self.binding = binding
        self.node = node
        self.warm = time.monotonic() + 40
        print(self.ns, node, binding, flush=True)
        preserve_source(binding, node)

    def mount(self, role, recovery=False):
        raw = Path("ci/nlm/client.yaml").read_text()
        node = "client-c" if role == "holder" else "server-b"
        pod = yaml.safe_load(raw.replace("CLIENT_NAME", role).replace("WORKER_NAME", node)
                             .replace("CLUSTER_IP", self.address))
        if not recovery:
            pod["spec"]["containers"][0]["command"] = ["sleep", "1800"]
        self.create(pod)
        run(*self.k, "wait", "--for=condition=Ready", "pod/" + role, "--timeout=180s", timeout=190)

    def delete(self):
        run(*self.k, "delete", "pod/holder", "pod/peer", "--timeout=90s", timeout=100)
        if self.driver:
            self.driver.stop()
            run(*self.k, "delete", self.server, "--timeout=90s", timeout=100)
        run(*self.k, "delete", "nfsexport/shared-files", "--cascade=foreground", "--timeout=120s", timeout=130)
        run("kubectl", "delete", "pv/tundra-" + self.uid, "--wait=false")
