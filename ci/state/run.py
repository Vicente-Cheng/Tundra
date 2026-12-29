"""E58. Compare state_dir and state_secret on the same disposable QEMU topology."""

import copy
from contextlib import nullcontext
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time

import yaml

import backend
import mitigation
import reconnect
import trials

sys.path[:0] = ["ci/safety", "lab28/ci/failover"]
import disks
import fenced
from fixture import Export, LAB, OTHER, preserve_source, require, run, wait
import partition
from policy import Binding
import returning
import transfer as t
from clients import check_clients

WORK = Path(os.environ["TUNDRA_LAB"])
IMAGE = os.environ["TUNDRA_EXPORTER_IMAGE"]
MODE = os.environ["BACKEND"]
CASE = os.environ["SCENARIO"]
CTL = ["./target/release/arcticwolfctl", "--socket", "/tmp/admin.sock", "--json", "metrics"]


class Share(Export):
    """Reuse the CSI client fixture without running the NFSExport controller."""

    def __init__(self, namespace):
        self.ns = namespace
        self.k = ["kubectl", "-n", namespace]
        if namespace == OTHER:
            run("kubectl", "create", "namespace", namespace)
            self.local_storage("server-a")
        service = next(yaml.safe_load_all(Path("ci/nlm/server.yaml").read_text()))
        self.create(service)
        self.address = self.get("service/nlm")["spec"]["clusterIP"]
        subprocess.run([*self.k, "create", "secret", "generic", "nlm", "--from-file=handle.key=/dev/stdin"],
                       input=os.urandom(32), check=True, timeout=30)
        if MODE == "secret":
            for obj in backend.access(namespace):
                self.create(obj)
        config, pv, claim, self.template = backend.resources(namespace, self.address, MODE, IMAGE)
        for obj in (config, pv, claim):
            self.create(obj)
        run(*self.k, "create", "configmap", "client", "--from-file=ci/nlm/locks.py",
            "--from-file=ci/recovery/io_probe.py")
        self.start("server-a", "primary")
        for role in ("holder", "peer"):
            self.mount(role, recovery=True)
        self.holder("until test -e /tmp/held; do sleep 1; done")
        self.probe("busy")
        check_clients(self.logs(), "recorded,")
        self.owner = self.ownership()
        if self.owner:
            require(self.owner[1] == "held", "primary did not claim state")
        self.original = self.identity()

    def start(self, node, name):
        require(not self.get("pods", "-l", "app=nlm")["items"], "previous exporter still present")
        obj = copy.deepcopy(self.template)
        obj["metadata"]["name"] = name
        obj["spec"]["nodeSelector"] = {"kubernetes.io/hostname": node}
        self.server = "pod/" + name
        self.create(obj)
        ip = wait(lambda: self.get(self.server)["status"].get("podIP"), timeout=180, interval=0.3)
        pod = self.get(self.server)
        self.binding = Binding(pod["metadata"]["uid"], ip, self.address)
        preserve_source(self.binding, node)
        require(not self.get(self.server)["status"].get("containerStatuses", [{}])[0].get("containerID"),
                "routing preparation was late")
        run(*self.k, "wait", "--for=condition=Ready", self.server, "--timeout=180s", timeout=190)
        pod = self.get(self.server)
        status, = pod["status"]["containerStatuses"]
        require(status["ready"] and not status["restartCount"] and pod["spec"]["nodeName"] == node
                and pod["metadata"]["uid"] == self.binding.uid and pod["spec"]["containers"][0]["image"] == IMAGE,
                "wrong writer")
        self.pod = pod
        self.container = status["containerID"].removeprefix("containerd://")
        require(re.fullmatch("[0-9a-f]{64}", self.container), "unknown container identity")
        print(self.ns, name, node, self.binding)

    def ownership(self):
        if MODE == "secret":
            return backend.ownership(self.get("secret/" + backend.STATE))
        return None

    def identity(self):
        pins = []
        for name in ("service/nlm", "secret/nlm", "configmap/nlm", "pvc/data", "pvc/shared",
                     "pvc/state" if MODE == "pvc" else "secret/" + backend.STATE):
            item = self.get(name)
            pins.append((item["metadata"]["uid"], item.get("spec", {}).get("volumeName")))
        for role in ("holder", "peer"):
            pod = self.get("pod/" + role)
            status, = pod["status"]["containerStatuses"]
            require(status["ready"] and not status["restartCount"], "client restarted")
            mount, = [line for line in run(*self.k, "exec", role, "--", "cat", "/proc/self/mountinfo").splitlines()
                      if line.split()[4] == "/data"]
            pins.append((pod["metadata"]["uid"], status["containerID"], mount))
        return pins

    def holder(self, script):
        return run(*self.k, "exec", "holder", "--", "timeout", "240", "sh", "-ec", script, timeout=250)

    def probe(self, mode):
        print(run(*self.k, "exec", "peer", "--", "python3", "/test/locks.py", mode,
                  "/data", self.address, timeout=240))

    def logs(self):
        return run(*self.k, "logs", self.server, "-c", "arcticwolf")

    def checkpoint(self, index):
        return json.loads(self.holder(f"touch /tmp/trace-heartbeats /tmp/checkpoint-{index}; "
                                      f"until test -s /tmp/heartbeat-{index}.json; do sleep 0.2; done; "
                                      f"cat /tmp/heartbeat-{index}.json"))

    def finish(self):
        require(self.identity() == self.original, "CSI clients, mounts or storage changed")
        self.probe("busy")
        self.holder("touch /tmp/release; until test -e /tmp/released; do sleep 1; done")
        self.probe("free")


def move(action, node):
    subprocess.run(["python3", "ci/failover/disks.py", action, node], check=True, timeout=150)


def power_loss(share):
    uid, ready = t.source_node()
    require(ready == "True", "unhealthy source")
    boot = share.get("node/server-a")["status"]["nodeInfo"]["bootID"]
    pair = (share.address, share.binding.pod)
    plans = {node: fenced.remote(t, node, read=pair) for node in fenced.CLIENTS}
    start, exited, offline = t.cut_power()
    require(start <= exited <= offline, "invalid power chronology")
    print("Verified source exit and both disk locks released")
    t.recover_dead_node(uid, share.pod, lambda event: print(event))
    for node in plans:
        require(fenced.remote(t, node, read=pair) == plans[node], "changed transport plan")
    for node, plan in plans.items():
        disks.check_writer(WORK, False)
        require(not share.get("pods", "-l", "app=nlm")["items"], "early writer")
        require(fenced.remote(t, node, commit=(*pair, "both", plan)) == [2049, 4045], "partial reset")
        print(node, "verified scoped NFS and NLM resets")
    return start, offline, (uid, boot)


def replace(share, result, trace=None):
    previous = share.binding
    target = "server-b" if CASE in ("planned", "power") else "server-a"
    before = share.checkpoint(0)
    if CASE == "power":
        start, offline, source = power_loss(share)
    else:
        start = time.monotonic_ns()
        if CASE == "kill":
            run(*returning.ssh(WORK), "sudo", "k3s", "ctr", "tasks", "kill", "--signal", "SIGKILL", share.container)
            wait(lambda: share.get(share.server)["status"]["phase"] == "Failed")
            status, = share.get(share.server)["status"]["containerStatuses"]
            require(status["state"]["terminated"]["exitCode"] == 137, "missing SIGKILL")
        run(*share.k, "delete", share.server, "--timeout=90s", timeout=100)
        offline = time.monotonic_ns()
        if CASE == "planned":
            move("detach", "server-a")
    if share.owner:
        uid, _, token = share.owner
        expected = "held" if CASE in ("kill", "power") else "given back"
        require(share.ownership() == (uid, expected, token), "unexpected predecessor handover")
        result["predecessor"] = expected
        print("Verified predecessor", expected)
    if target == "server-b":
        move("attach", target)
        returning.check_owner(WORK, target)
    launch = time.monotonic_ns()
    share.start(target, "replacement")
    result["ready_ms"] = (time.monotonic_ns() - start) / 1e6
    require(previous.uid != share.binding.uid, "writer did not change")
    if share.owner:
        successor = share.ownership()
        uid, state, token = successor
        require(uid == share.owner[0] and state == "held" and token != share.owner[2], "missing fresh claim")
    def grace():
        logs = share.logs()
        return t.GRACE in logs and logs

    result["stage"] = "grace observation"
    logs = wait(grace, timeout=150)
    result["grace_ms"] = (time.monotonic_ns() - start) / 1e6
    result["grace"] = [row.split(t.GRACE, 1)[1].strip() for row in logs.splitlines() if t.GRACE in row]
    print("Grace report", result["grace"])
    result["stage"] = "I/O verification"
    after = share.checkpoint(1)
    result.update(backend.recovery(after, start, offline, launch))
    if trace is not None:
        trace.update(start_ns=start, old=[previous.uid, previous.pod], new=[share.binding.uid, share.binding.pod],
                     write=reconnect.write_stats(before, after), fsync_ms=after["fsync"])
    print("Recovery", result)
    result["stage"] = "grace verification"
    require(t.check_grace(logs), "missing final grace")
    result["grace_verified"] = True
    result["stage"] = "lock verification"
    if CASE == "power":
        share.probe("busy")
        result["stage"] = "source return"
        returning.reboot(WORK)
        boot = returning.rejoin(WORK)
        wait(lambda: returning.returned(share.get("node/server-a"), *source, boot), timeout=240)
        t.k("taint", "node", "server-a", "node.kubernetes.io/out-of-service:NoExecute-")
        returning.check_guest(WORK)
        partition.check_paths(t, share.binding.pod, previous.pod)
        if share.owner:
            require(share.ownership() == successor, "A stole ownership")
        partition.marker(t)
        result["rejoined"] = True


def isolate(share, result):
    # The API path cannot carry kubectl exec to A during the fault.
    def frozen():
        raw = run(*returning.ssh(WORK), "sudo", "k3s", "crictl", "exec", share.container, *CTL)
        return json.loads(raw)["nlm_locks"]["frozen"]

    require(frozen() == 0, "locks already frozen")
    share.checkpoint(0)
    with partition.disconnect(share.binding.pod):
        # Reach VALID_FOR without losing kubelet readiness or triggering a takeover.
        time.sleep(19)
        result["drops"] = partition.drops()
        result["frozen"] = frozen()
        print("API partition", result)
        require(result["frozen"] == int(MODE == "secret"), "unexpected freeze state")
        partition.marker(t)
        require(share.ownership() == share.owner, "ownership changed during partition")
    wait(lambda: frozen() == 0, timeout=60)
    result["peak_ms"] = share.checkpoint(1)["gap"]
    require(share.ownership() == share.owner and share.get(share.server)["metadata"]["uid"] == share.binding.uid,
            "partition caused takeover")
    print("Verified fresh I/O during partition and same writer after healing")


def main(result):
    require(os.environ["RUNNER_ENVIRONMENT"] == "github-hosted" and WORK.is_absolute()
            and MODE in backend.BACKENDS and CASE in backend.CASES, "requires the disposable E58 lab")
    returning.check_owner(WORK, "server-a")
    result["stage"] = "initial locks"
    primary = Share(LAB)
    if CASE == "partition":
        result["stage"] = "partition"
        isolate(primary, result)
    else:
        target = primary
        if CASE in mitigation.CASES:
            target = Share(OTHER)
            require(primary.address != target.address, "duplicate Service")
            primary.probe("busy")
        result["stage"] = "replacement"
        if CASE in reconnect.CASES:
            trace = {}
            policy = nullcontext()
            if target is not primary:
                primary.checkpoint(0)
                policy = mitigation.compare(CASE, target.address, primary.address, trace)
            with policy, reconnect.observe(target, trace):
                replace(target, result, trace)
            result["stage"] = "transport verification"
            if target is not primary:
                trace["control_gap_ms"] = primary.checkpoint(1)["gap"]
            result["transport"] = trace
            print("E60 trace", json.dumps(trace))
            result["stage"] = "lock verification"
        else:
            replace(target, result)
        if target is not primary:
            target.finish()
            result["verified_exports"] += 1
    result["stage"] = "lock verification"
    primary.finish()
    result["verified_exports"] += 1
    if CASE in reconnect.CASES:
        result["stage"] = "transport verification"
        print("E60 timing", reconnect.analyze(result["transport"], result["first_ms"]))
        if CASE in mitigation.CASES:
            mitigation.verify(CASE, result["transport"])
    result["stage"] = "complete"


if __name__ == "__main__":
    record = trials.record()
    try:
        main(record)
    finally:
        print("State backend trial", record)
        trials.save(record)
