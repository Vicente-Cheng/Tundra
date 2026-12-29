"""E48. Drive the Go QEMU provider across independent process lifetimes."""

from datetime import datetime, timedelta, timezone
import fcntl
import json
import os
from pathlib import Path
import subprocess
import uuid

import fenced
from fixture import LAB, OTHER, require, wait
import partition
import qemu
import returning


def publish(directory, journal, filename="journal.json"):
    # Cooperate with the provider's directory lock. Only this trusted lab
    # supervisor publishes decisions. The command channel cannot write them.
    fd = os.open(directory, os.O_RDONLY | os.O_DIRECTORY)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX)
        tmp = directory / "next"
        with tmp.open("x") as out:
            json.dump(journal, out)
            out.flush()
            os.fsync(out.fileno())
        tmp.replace(directory / filename)
        os.fsync(fd)
    finally:
        os.close(fd)


def call(action, payload, reject=False):
    binary = ["bin/qemu-provider"]
    if os.environ.get("SCENARIO") == "controller":
        binary = ["bin/tundra-fence", "--dir", str(Path(os.environ["TUNDRA_LAB"]) / "e51"),
                  "--adapter", str(Path("ci/safety/fence_adapter.py").resolve()), "--namespace", "tundra-system"]
    child = subprocess.run([*binary, action], text=True, input=json.dumps(payload),
                           stdout=subprocess.PIPE, timeout=210)
    require(child.returncode == (2 if reject else 0), f"{action} unexpected exit {child.returncode}")
    print(f"Fresh provider process {action}: {'rejected' if reject else 'OK'}", flush=True)
    if action in ("observe", "checkpoint", "elect", "advance") and not reject:
        return json.loads(child.stdout)


def reject_exporter(t, export, original, grant):
    # Kubernetes allows an image update without changing the Pod UID. Keep
    # the gate, read-only mounts and verification command intact throughout.
    uid = grant["Request"]["Proof"]["Operation"]["Successor"]["PodUID"]
    image = os.environ["TUNDRA_EXPORTER_IMAGE"]
    require(image != qemu.IMAGE, "missing exporter image")

    def change(before, after):
        field = "/spec/containers/0/image"
        patch = [{"op": "test", "path": "/metadata/uid", "value": uid},
                 {"op": "test", "path": "/spec/schedulingGates", "value": [{"name": qemu.GATE}]},
                 {"op": "test", "path": field, "value": before},
                 {"op": "replace", "path": field, "value": after}]
        t.k("patch", "pod/" + qemu.POD, "--type=json", "-p", json.dumps(patch))

    change(qemu.IMAGE, image)
    call("admit", grant, reject=True)
    fenced.guard(t, export, original)
    change(image, qemu.IMAGE)
    print("E48 rejected ArcticWolf image substitution on the same gated Pod before disk attachment")


def exercise(t, export, control, probe):
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted" and os.environ.get("SCENARIO") == "provider"
            and export.ns == LAB and control.ns == OTHER, "requires the disposable E48 lab")
    work = Path(os.environ["TUNDRA_LAB"])
    directory = work / "e48"
    directory.mkdir(mode=0o700)
    attempt = str(uuid.uuid4())
    t.k("taint", "node", "server-b", qemu.GATE + "=only:NoSchedule")
    export.create(qemu.probe(attempt))
    source = fenced.inspect_source(t, export)
    old, original, pair, plans, uid = source
    op = qemu.operation(work, attempt, old["metadata"]["uid"], pair[1])
    before = export.get("node/server-a")["status"]["nodeInfo"]["bootID"]
    other = (control.address, control.binding.pod)
    untouched = {node: fenced.remote(t, node, read=other) for node in fenced.CLIENTS}
    expires = (datetime.now(timezone.utc) + timedelta(minutes=15)).strftime("%Y-%m-%dT%H:%M:%SZ")
    fence = {"Operation": op, "Decision": {"Ref": "hold/" + attempt, "Term": 1, "ExpiresAt": expires}}
    journal = {"Fence": fence, "Plans": plans}
    publish(directory, journal)
    call("enroll", op)
    t.k("exec", "holder", "--", "python3", "-c",
        "import os,sys; f=open('/data/committed','x'); f.write(sys.argv[1]); f.flush(); os.fsync(f.fileno())", attempt)
    with partition.disconnect():
        wait(lambda: t.source_node() == (uid, "Unknown"), timeout=120)
        print("E48 A is Unknown, API packets dropped", partition.drops())
        partition.check_live_source(t, export, source, work)
        partition.marker(t)
        probe("busy")
        call("fence", fence)
        # Lose the first command acknowledgement. A replay must not try
        # to signal the dead VM again.
        call("fence", fence)
        status = call("observe", op)
        require(status["Recovery"] is None and status["Proof"]["Epoch"] == 2, "unexpected ownership")
        t.recover_dead_node(uid, old, lambda label: print("E48", label))
    request = {"Proof": status["Proof"], "PlanDigest": qemu.plan_digest(plans),
               "Decision": {"Ref": "reset/" + attempt, "Term": 2, "ExpiresAt": expires}}
    call("grant", request, reject=True)
    fenced.guard(t, export, original)
    for node in fenced.CLIENTS:
        require(fenced.remote(t, node, read=pair) == plans[node], "changed reset plan")
    for node in fenced.CLIENTS:
        require(call("observe", op) == status, "proof changed before reset")
        fenced.guard(t, export, original)
        reply = fenced.remote(t, node, commit=(*pair, "both", plans[node]), save=attempt)
        require(reply == [2049, 4045], "partial reset")
        print(f"E48 {node} kernel confirmed {reply}")
    journal["Recovery"] = request
    # Check the complete barrier before publishing. The provider checks
    # both node-local receipts independently before grant and attachment.
    qemu.verify_receipts(t, op, plans)
    publish(directory, journal)
    stale = dict(request, Decision=dict(request["Decision"], Term=1))
    call("grant", stale, reject=True)
    call("grant", request)
    granted = call("observe", op)
    grant = granted["Recovery"]
    require(grant["Request"]["PlanDigest"] == request["PlanDigest"], "wrong grant")
    call("grant", request)
    require(call("observe", op) == granted, "grant changed on replay")
    call("admit", dict(grant, Ref="old"), reject=True)
    fenced.guard(t, export, original)
    reject_exporter(t, export, original, grant)
    call("admit", grant)
    call("admit", grant)
    require(call("observe", op) == granted, "lost grant after admission")
    returning.reboot(work)
    boot = returning.rejoin(work)
    wait(lambda: returning.returned(export.get("node/server-a"), uid, before, boot), timeout=240)
    t.k("taint", "node", "server-a", "node.kubernetes.io/out-of-service:NoExecute-")
    returning.check_guest(work)
    require(export.get("pod/" + qemu.POD)["metadata"]["uid"] == op["Successor"]["PodUID"],
            "probe identity changed")
    for node in fenced.CLIENTS:
        require(fenced.remote(t, node, read=other) == untouched[node], "control sockets changed")
    qemu.require_offline(t, op)
    returning.check_owner(work, "server-b")
    print("E48 A returned without either disk. No ordinary exporter admitted.")
