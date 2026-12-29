"""E45 through E47. Fence A, recover selected client transports and only then attach on B."""

from contextlib import contextmanager
import json
import os
from pathlib import Path
import subprocess
import sys
import time
import uuid

from fixture import Export, LAB, OTHER, require, run, wait
from transport import PORTS

CLIENTS = ("client-c", "server-b")


def remote(t, node, **operation):
    require(node in CLIENTS, "unknown NFS client")
    ssh = [] if node == "client-c" else t.worker_b()
    script = Path(__file__).with_name("transport.py").read_text()
    arg = json.dumps(operation).encode().hex()
    return json.loads(run(*ssh, "sudo", "python3", "-", arg, data=script, timeout=20))


def pin(export):
    # The controller clears status.endpoint while replacing the exporter.
    # Check live UIDs and addresses even during that interval.
    svc = export.get("service/nfs-" + export.uid)
    obj = export.get("nfsexport/shared-files")
    meta = svc["metadata"]
    require(obj["metadata"]["uid"] == export.uid and not obj["metadata"].get("deletionTimestamp")
            and obj["spec"]["locking"]["enabled"] and not meta.get("deletionTimestamp")
            and svc["spec"]["clusterIP"] == export.address and svc["spec"]["type"] == "ClusterIP"
            and svc["spec"]["selector"]["storage.polr.io/export-uid"] == export.uid
            and any(r.get("controller") and r["uid"] == export.uid and r["kind"] == "NFSExport"
                    for r in meta["ownerReferences"]), "lost the original locking Service")
    return meta["uid"], obj["metadata"]["generation"], obj["status"]["sourcePVCUID"], obj["status"]["statePVCUID"]


def guard(t, export, original):
    require(pin(export) == original, "export or storage identity changed")
    pending = t.exporter(export.uid)
    require(not pending or not pending["spec"].get("nodeName"), "replacement already scheduled")
    slices = export.get("endpointslices", "-l", "kubernetes.io/service-name=nfs-" + export.uid)
    require(not any(s.get("endpoints") for s in slices["items"]), "Service still has a backend")
    from disks import check_writer
    check_writer(Path(os.environ["TUNDRA_LAB"]), False)


def inspect_source(t, export):
    old = t.exporter(export.uid)
    require(t.ready(old) and old["spec"]["nodeName"] == "server-a"
            and old["metadata"]["uid"] == export.binding.uid
            and old["status"]["podIP"] == export.binding.pod, "unexpected exporter before power loss")
    original = pin(export)
    pair = (export.address, export.binding.pod)
    plans = {node: remote(t, node, read=pair) for node in CLIENTS}
    print("Pre-cut client sockets", plans, flush=True)
    node_uid, status = t.source_node()
    require(status == "True", "A already unhealthy")
    return old, original, pair, plans, node_uid


def release_source(t, export, old, original, node_uid, mark):
    # #28 verifies the QEMU pidfd, VM exit and release of BOTH image writer
    # locks. Neither node heartbeat loss nor an empty Service proves fencing.
    start, exited, detached = t.cut_power()
    mark("A exited", start, exited)
    mark("both disks released", start, detached)
    t.recover_dead_node(node_uid, old, lambda label: mark(label, start))
    guard(t, export, original)
    return start, detached


def fence_and_reset(t, export, control, mode, mark, *, source=None):
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted" and export.ns == LAB
            and mode in PORTS, "requires the disposable E45 lab")
    old, original, pair, plans, node_uid = source or inspect_source(t, export)
    start, detached = release_source(t, export, old, original, node_uid, mark)
    # Both clients must pass before either is touched. Recheck locally at
    # commit as well. A partial failure aborts the lab before disk attachment.
    for node in CLIENTS:
        require(remote(t, node, read=pair) == plans[node], f"{node} transport identity changed")
    other = (control.address, control.binding.pod)
    require(other[0] != pair[0] and other[1] != pair[1], "overlapping control export")
    untouched = remote(t, "client-c", read=other)
    for node in CLIENTS:
        guard(t, export, original)
        closed = remote(t, node, commit=(*pair, mode, plans[node]))
        require(closed == list(PORTS[mode]), f"{node} incomplete reset")
        print(f"{node} kernel confirmed reset of {closed}", flush=True)
    mark("selected sockets reset", start)
    require(remote(t, "client-c", read=other) == untouched, "control sockets changed")
    print("Unchanged control NFS and NLM sockets", untouched, flush=True)
    guard(t, export, original)
    return start, detached


def transfer(t, export, control, mode, *, source=None):
    timing = {}

    def mark(label, start, stamp=None):
        timing[label] = ((stamp or time.monotonic_ns()) - start) / 1e6
        print(f"{label} at {timing[label]:.1f} ms after power cut", flush=True)

    marker = str(uuid.uuid4())
    t.k("exec", "holder", "--", "python3", "-c",
        "import os,sys; f=open('/data/committed','x'); f.write(sys.argv[1]); f.flush(); os.fsync(f.fileno())", marker)
    start, detached = fence_and_reset(t, export, control, mode, mark, source=source)
    attaching, new = attach(t, export, start, mark)
    verify(t, export, new, marker, start, detached, attaching, mark, timing)
    print("E47" if source else "E45", mode, "timings (ms)", json.dumps(timing), flush=True)
    return timing


def attach(t, export, start, mark):
    attaching = time.monotonic_ns()
    subprocess.run([sys.executable, "ci/failover/disks.py", "attach", "server-b"], check=True)
    mark("B attached", start)
    wait(lambda: t.ready(t.exporter(export.uid)), timeout=240)
    new = t.exporter(export.uid)
    require(new["spec"]["nodeName"] == "server-b" and new["metadata"]["uid"] != export.binding.uid,
            "expected a replacement on B")
    mark("B ready", start)
    return attaching, new


def verify(t, export, new, marker, start, detached, attaching, mark, timing):
    try:
        wait(lambda: t.check_grace(t.k("logs", new["metadata"]["name"], "-c", "arcticwolf")))
    except (RuntimeError, TimeoutError):
        t.diagnose_grace_failure(export.address, new)
        raise
    print(t.GRACE, t.EXPECTED, flush=True)
    mark("grace confirmed", start)
    # Controller tests must prove post-grace I/O before the controller can publish Ready.
    if not export.driver:
        export.ready()
    report = json.loads(t.k("exec", "holder", "--", "timeout", "420", "sh", "-ec",
                            "touch /tmp/checkpoint-1; until test -s /tmp/heartbeat-1.json; do sleep 0.2; done; "
                            "cat /tmp/heartbeat-1.json", timeout=430))
    timing.update(t.recovery(report, start, detached, attaching))
    require(report["verified_ns"][-1] >= start + timing["grace confirmed"] * 1e6, "no fresh I/O after grace")
    require(t.k("exec", "peer", "--", "cat", "/data/committed", timeout=420) == marker, "lost committed data")


@contextmanager
def isolated_export():
    # Separate local-path volumes on B survive the power cut. This namespace
    # is deliberately outside the callback agent's allowlist.
    run("kubectl", "create", "namespace", OTHER)
    control = Export(OTHER, node="server-b")
    for role in ("holder", "peer"):
        control.mount(role, recovery=True)

    def holder(command):
        run(*control.k, "exec", "holder", "--", "timeout", "90", "sh", "-ec", command, timeout=100)

    def probe(mode):
        print(run(*control.k, "exec", "peer", "--", "python3", "/test/locks.py",
                  mode, "/data", control.address, timeout=120))

    holder("until test -f /tmp/held; do sleep 1; done; touch /tmp/checkpoint-0; "
           "until test -s /tmp/heartbeat-0.json; do sleep 1; done")
    probe("busy")
    try:
        yield control
    finally:
        require(control.snapshot() == (control.binding, "server-b"), "control exporter changed")
        holder("touch /tmp/checkpoint-1; until test -s /tmp/heartbeat-1.json; do sleep 1; done")
        report = json.loads(run(*control.k, "exec", "holder", "--", "cat", "/tmp/heartbeat-1.json"))
        require(report["samples"] > 1, "missing control heartbeat samples")
        print(f"Control export verified {report['samples']} samples, maximum gap {report['gap']:.1f} ms")
        probe("busy")
        holder("touch /tmp/release; until test -f /tmp/released; do sleep 1; done")
        probe("free")
        control.delete()
