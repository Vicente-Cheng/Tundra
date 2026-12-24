"""Verify the same CSI holder across planned and abrupt exporter transfers."""

from ipaddress import IPv4Address
import json
import os
from pathlib import Path
import subprocess
import sys
import time
import uuid

from disks import LABEL, NODES
from power_loss import cut_power
from clients import check_clients

GRACE = "Locks: the grace period is over:"
EXPECTED = "2 of 2 recorded client(s) told, 2 reclaim(s) granted, 0 refused"


def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def k(*args, timeout=30):
    return subprocess.check_output(["kubectl", "-n", "tundra-lab", *args], text=True, timeout=timeout).strip()


def identity(uid):
    items = json.loads(k("get", "nfsexport/shared-files", f"service/nfs-{uid}", "pvc/data", "pvc/state",
                         "pvc/shared", "pod/holder", "pod/peer", "-o", "json"))["items"]
    objects = {item["metadata"]["name"]: item for item in items}
    export = objects["shared-files"]
    status = export["status"]
    service = objects[f"nfs-{uid}"]
    require(export["metadata"]["uid"] == uid and status["handleKeyDigest"], "missing export identity")
    require(status["endpoint"]["server"] == service["spec"]["clusterIP"], "unexpected endpoint")
    claims = {}
    for name in ("data", "state", "shared"):
        claim = objects[name]
        require(claim["status"]["phase"] == "Bound", f"{name} is unbound")
        claims[name] = (claim["metadata"]["uid"], claim["spec"]["volumeName"])
    require(status["sourcePVCUID"] == claims["data"][0] and status["statePVCUID"] == claims["state"][0],
            "export has different data or recovery storage")
    clients = {}
    for name, node in (("holder", "client-c"), ("peer", "server-b")):
        pod = objects[name]
        container, = pod["status"]["containerStatuses"]
        require(pod["spec"]["nodeName"] == node and container["ready"] and container["restartCount"] == 0,
                f"{name} moved, restarted or stopped")
        mounts = k("exec", name, "--", "cat", "/proc/self/mountinfo").splitlines()
        mount, = [line for line in mounts if line.split()[4] == "/data"]
        clients[name] = (pod["metadata"]["uid"], container["containerID"], mount)
    return service["metadata"]["uid"], status["endpoint"], status["handleKeyDigest"], claims, clients


def exporter(uid):
    pods = json.loads(k("get", "pods", "-l", f"storage.polr.io/export-uid={uid}", "-o", "json"))["items"]
    require(len(pods) <= 1, "multiple exporter Pods")
    return pods[0] if pods else None


def ready(pod):
    return pod and any(c["type"] == "Ready" and c["status"] == "True"
                       for c in pod["status"].get("conditions", []))


def check_grace(logs):
    summaries = [line.split(GRACE, 1)[1].strip() for line in logs.splitlines() if GRACE in line]
    if not summaries:
        return False
    check_clients(logs, "told of the restart at ")
    require(summaries == [EXPECTED] and "its lock is refused" not in logs, f"unexpected grace result {summaries}")
    return True


def recovery(report, start, detached, attaching):
    # C and the workflow share CLOCK_MONOTONIC. Bracket the interval when
    # neither guest has the disks, excluding writes that finished on A.
    stamps = report["verified_ns"]
    require(len(stamps) == report["samples"] + 1 and stamps[0] < start <= detached < attaching,
            "missing baseline or inconsistent clocks")
    require(all(a < b for a, b in zip(stamps, stamps[1:])), "invalid heartbeat order")
    for before, after in zip(stamps, stamps[1:]):
        if after >= detached:
            require(after >= attaching, "verified write while both disks were detached")
            return {"first verified I/O": (after - start) / 1e6, "I/O gap across transfer": (after - before) / 1e6,
                    "peak fsync": report["fsync"], "maximum I/O gap": report["gap"]}
    raise RuntimeError("no verified I/O after disk transfer")


def source_node():
    node = json.loads(k("get", "node/server-a", "-o", "json"))
    condition, = [c for c in node["status"]["conditions"] if c["type"] == "Ready"]
    require(node["metadata"]["labels"].get(LABEL) == "active", "A does not own both disks")
    return node["metadata"]["uid"], condition["status"]


def recover_dead_node(node_uid, old, mark):
    # Never use loss of heartbeats as proof that disk access has stopped.
    # This runs only after the pidfd and both disk checks have passed.
    deadline = time.monotonic() + 150
    while time.monotonic() < deadline:
        uid, status = source_node()
        require(uid == node_uid, "server-a was replaced during detection")
        if status in ("False", "Unknown"):
            mark("A Ready=" + status)
            break
        time.sleep(1)
    else:
        raise TimeoutError("Kubernetes did not detect server-a loss")

    pod = "pod/" + old["metadata"]["name"]
    require(k("get", pod, "-o", "jsonpath={.metadata.uid}") == old["metadata"]["uid"],
            "original Pod disappeared before out-of-service handling")
    k("label", "node", "server-a", LABEL + "-")
    k("taint", "node", "server-a", "node.kubernetes.io/out-of-service=nodeshutdown:NoExecute")
    mark("out-of-service taint applied")
    k("wait", "--for=delete", pod, "--timeout=120s", timeout=130)
    mark("old Pod gone")


def worker_b():
    work = Path(os.environ["TUNDRA_LAB"])
    return ["ssh", "-i", str(work / "id"), "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
            "-o", f"UserKnownHostsFile={work}/known_hosts", "ubuntu@" + NODES["server-b"]]


def inspect_clients(service, old, reset):
    script = Path(__file__).with_name("transports.py").read_text()
    args = ["sudo", "python3", "-", str(IPv4Address(service)), str(IPv4Address(old)), "reset" if reset else "observe"]
    for node in ("client-c", "server-b"):
        print(f"Checking {node} transports before disk attachment")
        ssh = [] if node == "client-c" else worker_b()
        subprocess.run([*ssh, *args], input=script, text=True, check=True, timeout=30)


def diagnose_grace_failure(service, new):
    # Diagnostics never substitute for the original grace or peer checks.
    try:
        print("Grace check failed. Checking exclusion on the original CSI peer.")
        print(k("exec", "peer", "--", "python3", "/test/locks.py", "busy", "/data", service, timeout=45))
    except subprocess.SubprocessError as error:
        print(f"Peer diagnostic failed: {error}")
    try:
        print(k("exec", "holder", "--", "sh", "-ec",
                'test ! -e /tmp/release; for fd in /proc/1/fd/*; do '
                'case "$(readlink "$fd")" in /data/flock|/data/fcntl) readlink "$fd"; '
                'cat "/proc/1/fdinfo/${fd##*/}";; esac; done', timeout=10))
    except subprocess.SubprocessError as error:
        print(f"Holder diagnostic failed: {error}")
    try:
        pod = str(IPv4Address(new["status"]["podIP"]))
        subprocess.run([*worker_b(), "sudo", "python3", "-u", "-", pod, service],
                       input=Path(__file__).with_name("fresh_peer.py").read_text(),
                       text=True, timeout=45, check=True)
    except subprocess.SubprocessError as error:
        print(f"Fresh peer diagnostic failed: {error}")


def move(uid, old, abrupt, reset=False):
    timing = {}
    disk = [sys.executable, "ci/failover/disks.py"]

    def mark(label, stamp=None):
        timing[label] = ((stamp or time.monotonic_ns()) - start) / 1e6
        print(f"{label}: {timing[label]:.1f} ms from {origin}", flush=True)

    if abrupt:
        origin = "VM power cut"
        node_uid, status = source_node()
        require(status == "True", "server-a was unhealthy before the power cut")
        start, exited, detached = cut_power()
        mark("A VM exited", exited)
        mark("both disk writer locks released", detached)
        recover_dead_node(node_uid, old, mark)
    else:
        origin = "deletion request"
        k("cordon", "server-a")
        start = time.monotonic_ns()
        k("delete", "pod/" + old["metadata"]["name"], "--wait", "--timeout=90s", timeout=100)
        mark("old Pod gone")

    pending = exporter(uid)
    require(not pending or not pending["spec"].get("nodeName"), "replacement scheduled before transfer")
    service = str(IPv4Address(k("get", "service/nfs-" + uid, "-o", "jsonpath={.spec.clusterIP}")))
    if abrupt:
        inspect_clients(service, old["status"]["podIP"], reset)
        mark("client sockets reset" if reset else "client sockets inspected")
    else:
        subprocess.run([*disk, "detach", "server-a"], check=True)
        detached = time.monotonic_ns()
        mark("disks detached", detached)
    attaching = time.monotonic_ns()
    subprocess.run([*disk, "attach", "server-b"], check=True)
    mark("disks mounted and B labeled")

    deadline = time.monotonic() + 240
    while time.monotonic() < deadline:
        new = exporter(uid)
        if new and new["spec"].get("nodeName"):
            require(new["spec"]["nodeName"] == "server-b" and new["metadata"]["uid"] != old["metadata"]["uid"],
                    "expected a new exporter on B")
            if "scheduled on B" not in timing:
                mark("scheduled on B")
            if ready(new):
                break
        time.sleep(0.5)
    else:
        raise TimeoutError("exporter on B did not become ready")
    mark("ready on B")
    name = new["metadata"]["name"]
    print(f"Exporter {old['metadata']['name']} on A -> {name} on B", flush=True)
    deadline = time.monotonic() + 90
    while time.monotonic() < deadline:
        logs = k("logs", name, "-c", "arcticwolf")
        try:
            complete = check_grace(logs)
        except RuntimeError:
            diagnose_grace_failure(service, new)
            raise
        if complete:
            print(GRACE, EXPECTED)
            mark("grace confirmed")
            break
        time.sleep(1)
    else:
        raise TimeoutError("missing end-of-grace summary")
    k("wait", "--for=condition=Ready", "nfsexport/shared-files", "--timeout=60s", timeout=70)
    # An abrupt loss can leave an established client transport waiting for
    # hard-mount retransmissions. Bound observation without changing the mount.
    limit = 420 if abrupt else 180
    report = json.loads(k("exec", "holder", "--", "timeout", str(limit), "sh", "-ec",
                          "touch /tmp/checkpoint-1; until test -s /tmp/heartbeat-1.json; do sleep 0.2; done; "
                          "cat /tmp/heartbeat-1.json", timeout=limit + 10))
    timing.update(recovery(report, start, detached, attaching))
    require(report["verified_ns"][-1] >= start + timing["grace confirmed"] * 1e6,
            "missing fresh I/O after grace")
    current = exporter(uid)
    require(ready(current) and current["metadata"]["uid"] == new["metadata"]["uid"]
            and current["status"]["containerStatuses"][0]["restartCount"] == 0, "unstable replacement")
    return timing


def main():
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted", "disposable runner required")
    _, uid, scenario = sys.argv
    require(scenario in ("E40", "E41"), "unknown transfer scenario")
    abrupt = scenario == "E41"
    old = exporter(uid)
    require(ready(old) and old["spec"]["nodeName"] == "server-a", "expected a healthy exporter on A")
    original = identity(uid)
    marker = str(uuid.uuid4())
    k("exec", "holder", "--", "python3", "-c",
      "import os,sys; f=open('/data/committed','x'); f.write(sys.argv[1]); f.flush(); os.fsync(f.fileno())", marker)
    reset = abrupt and os.environ.get("TUNDRA_RESET_STALE") == "true"
    timing = move(uid, old, abrupt, reset=reset)
    require(identity(uid) == original, "export, storage, client or CSI mount identity changed")
    require(k("exec", "peer", "--", "cat", "/data/committed", timeout=420 if abrupt else 180) == marker,
            "committed data missing from B")
    print("Verified both original mounts, clients, export, storage and committed marker")
    print(scenario, "timings (ms)", json.dumps(timing))
    with Path(os.environ["GITHUB_STEP_SUMMARY"]).open("a") as summary:
        title = "E40 planned"
        if abrupt:
            title = "E41 with scoped socket reset" if reset else "E41 without socket reset"
        origin = "VM power cut" if abrupt else "Pod deletion request"
        print(f"### {title} transfer from A to B\n", file=summary)
        print("| Milestone or duration | ms |\n|---|---:|", file=summary)
        for label, ms in timing.items():
            print(f"| {label} | {ms:.1f} |", file=summary)
        print(f"\nMilestones start at the {origin}. Gaps include the 200 ms sample interval. "
              "Grace confirmation includes log polling.\n\n" + EXPECTED, file=summary)


if __name__ == "__main__":
    main()
