"""E40 moves the live export while the original CSI holder keeps its descriptors."""

import json
import os
from pathlib import Path
import subprocess
import sys
import time
import uuid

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


def move(uid, old):
    k("cordon", "server-a")
    timing = {}
    start = time.monotonic_ns()

    def mark(label):
        timing[label] = (time.monotonic_ns() - start) / 1e6
        print(f"{label}: {timing[label]:.1f} ms from deletion request", flush=True)

    k("delete", "pod/" + old["metadata"]["name"], "--wait", "--timeout=90s", timeout=100)
    mark("old Pod gone")
    pending = exporter(uid)
    require(not pending or not pending["spec"].get("nodeName"), "replacement scheduled before detach")
    disk = [sys.executable, "ci/failover/disks.py"]
    subprocess.run([*disk, "detach", "server-a"], check=True)
    detached = time.monotonic_ns()
    mark("disks detached")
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
        if check_grace(logs):
            print(GRACE, EXPECTED)
            mark("grace confirmed")
            break
        time.sleep(1)
    else:
        raise TimeoutError("missing end-of-grace summary")
    k("wait", "--for=condition=Ready", "nfsexport/shared-files", "--timeout=60s", timeout=70)
    report = json.loads(k("exec", "holder", "--", "timeout", "180", "sh", "-ec",
                          "touch /tmp/checkpoint-1; until test -s /tmp/heartbeat-1.json; do sleep 0.2; done; "
                          "cat /tmp/heartbeat-1.json", timeout=190))
    timing.update(recovery(report, start, detached, attaching))
    require(report["verified_ns"][-1] >= start + timing["grace confirmed"] * 1e6,
            "missing fresh I/O after grace")
    current = exporter(uid)
    require(ready(current) and current["metadata"]["uid"] == new["metadata"]["uid"]
            and current["status"]["containerStatuses"][0]["restartCount"] == 0, "unstable replacement")
    return timing


def main():
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted", "disposable runner required")
    uid = sys.argv[1]
    old = exporter(uid)
    require(ready(old) and old["spec"]["nodeName"] == "server-a", "expected a healthy exporter on A")
    original = identity(uid)
    marker = str(uuid.uuid4())
    k("exec", "holder", "--", "python3", "-c",
      "import os,sys; f=open('/data/committed','x'); f.write(sys.argv[1]); f.flush(); os.fsync(f.fileno())", marker)
    timing = move(uid, old)
    require(identity(uid) == original, "export, storage, client or CSI mount identity changed")
    require(k("exec", "peer", "--", "cat", "/data/committed", timeout=180) == marker,
            "committed data missing from B")
    print("Verified both original mounts, clients, export, storage and committed marker")
    print("E40 timings (ms)", json.dumps(timing))
    with Path(os.environ["GITHUB_STEP_SUMMARY"]).open("a") as summary:
        print("### E40 planned transfer from A to B\n", file=summary)
        print("| Milestone or duration | ms |\n|---|---:|", file=summary)
        for label, ms in timing.items():
            print(f"| {label} | {ms:.1f} |", file=summary)
        print("\nMilestones start at the Pod deletion request. Gaps include the 200 ms sample interval. "
              "Grace confirmation includes log polling.\n\n" + EXPECTED, file=summary)


if __name__ == "__main__":
    main()
