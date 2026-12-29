"""E51 hardware checks under the lab provider's directory lock."""

import base64
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import time
from types import SimpleNamespace

import fenced
from fixture import require
import qemu
import returning

POD = "standard-successor"
GATE = "test.tundra.io/standard"
RUN = "TUNDRA_LAB_RUN_ID"


def operation(work, attempt, old_uid, old_ip):
    return qemu.operation(work, attempt, old_uid, old_ip, POD, "e51")


def spec_digest(pod, config, secret, key_digest):
    # Only the scheduling gate and assigned node change during admission.
    # Verify those independently. Never print the key or include it in the journal.
    spec = {k: v for k, v in pod["spec"].items() if k not in ("schedulingGates", "nodeName")}
    key = base64.b64decode(secret["data"]["handle.key"], validate=True)
    require(hashlib.sha256(key).hexdigest() == key_digest, "signing key changed")
    return "sha256:" + qemu.plan_digest([spec, config["data"], config.get("binaryData", {}),
                                        secret["metadata"]["uid"], config["metadata"]["uid"], key_digest])


def target(op, run_id, running):
    pod = qemu.get("pod/" + POD)
    spec = pod["spec"]
    server, = spec["containers"]
    init, *sidecars = spec["initContainers"]
    if os.environ.get("TUNDRA_MANAGER_MODE") == "fast":
        heartbeat, = sidecars
        require(heartbeat["name"] == "heartbeat" and heartbeat["restartPolicy"] == "Always"
                and heartbeat["image"] == os.environ["TUNDRA_SIDECAR_IMAGE"]
                and heartbeat["args"] == ["--heartbeat"], "unexpected heartbeat sidecar")
    else:
        require(not sidecars, "unexpected sidecar")
    image = os.environ["TUNDRA_EXPORTER_IMAGE"]
    if server["image"] != image or init["image"] != image:
        raise qemu.UnsupportedImage("E51 rejected exporter image substitution")
    require(pod["metadata"]["uid"] == op["Successor"]["PodUID"] and not pod["metadata"].get("deletionTimestamp")
            and spec["nodeSelector"]["kubernetes.io/hostname"] == "server-b"
            and spec["restartPolicy"] == "Never" and not spec.get("ephemeralContainers")
            and server["env"] == [{"name": RUN, "value": run_id}]
            and init["command"] == ["sleep", "3"], "unexpected E51 workload")
    require(any(t["key"] == GATE and t.get("value") == "only" and t["effect"] == "NoSchedule"
                for t in qemu.get("node/server-b")["spec"]["taints"]), "B lost its taint")
    if running:
        status, = pod["status"]["containerStatuses"]
        require(spec.get("nodeName") == "server-b" and not spec.get("schedulingGates")
                and status["ready"] and not status["restartCount"] and status["containerID"],
                "exporter stopped or restarted")
    else:
        require(not spec.get("nodeName") and spec.get("schedulingGates") == [{"name": GATE}],
                "successor already admitted")
    name = "nfs-" + op["ExportUID"]
    return pod, spec_digest(pod, qemu.get("configmap/" + name), qemu.get("secret/" + name), op["HandleKeyDigest"])


def unexpired(entry):
    require(datetime.now(timezone.utc) < datetime.fromisoformat(entry["ExpiresAt"]), "expired E51 authority")


def launch(t, work, journal, op):
    directory = work / "e51"
    record = json.loads((directory / "provider.json").read_text())
    grant = record["Status"]["Standard"]
    transfer = record["Coordinator"]["Transfer"]
    approval = transfer["Approval"]
    require(record["InFlight"] == "start" and not record["Attached"]
            and record["Coordinator"]["Version"]["Term"] == approval["Decision"]["Term"]
            and transfer["Phase"] == "AwaitStart" and grant["Ref"] == transfer["StartRef"]
            and grant["RunID"] == journal["RunID"] and grant["Request"] == approval,
            "missing durable launch reservation")

    def check():
        unexpired(approval["Proof"])
        unexpired(approval["Decision"])
        require(not (Path("/proc") / (work / "server-a/pid").read_text().strip()).exists()
                and not (work / "server-a/return.pid").exists(), "source returned")

    check()
    (directory / "attaching").write_text(str(time.monotonic_ns()))
    subprocess.run([sys.executable, "ci/failover/disks.py", "attach", "server-b"], check=True)
    returning.check_owner(work, "server-b")
    (directory / "attached").write_text(str(time.monotonic_ns()))
    qemu.verify_receipts(t, op, journal["Plans"])
    pod, digest = target(op, journal["RunID"], False)
    require(digest == approval["SpecDigest"], "workload changed after attachment")
    check()
    # Test the whole admitted spec atomically with opening the scheduling gate.
    patch = [{"op": "test", "path": "/metadata/uid", "value": op["Successor"]["PodUID"]},
             {"op": "test", "path": "/spec", "value": pod["spec"]},
             {"op": "remove", "path": "/spec/schedulingGates"}]
    (directory / "gate requested").write_text(str(time.monotonic_ns()))
    t.k("patch", "pod/" + POD, "--type=json", "-p", json.dumps(patch))
    t.k("wait", "--for=condition=Ready", "pod/" + POD, "--timeout=120s", timeout=130)
    (directory / "Pod Ready").write_text(str(time.monotonic_ns()))
    active, digest = target(op, journal["RunID"], True)
    require(digest == approval["SpecDigest"], "unexpected running workload")
    (directory / "container").write_text(active["status"]["containerStatuses"][0]["containerID"])
    print("E51 one reserved run started on B")


def reset_clients(t, journal, record, op):
    progress = record["Coordinator"]
    status = record["Status"]
    plans = journal["Plans"]
    require(progress["ResetsReserved"] and progress["Transfer"]["Phase"] == "AwaitResets"
            and not status.get("Standard") and not status.get("Recovery") and not record["Attached"]
            and set(plans) == set(fenced.CLIENTS), "missing exclusive reset reservation")
    export = SimpleNamespace(uid=op["ExportUID"], address=op["ClusterIP"], get=qemu.get)
    pins = (op["ServiceUID"], op["Generation"], op["Data"]["ClaimUID"], op["State"]["ClaimUID"])
    pair = (op["ClusterIP"], op["SourceIP"])
    for node in fenced.CLIENTS:
        require(fenced.remote(t, node, read=pair) == plans[node], f"{node} changed plan")
    for node in fenced.CLIENTS:
        fenced.guard(t, export, pins)
        unexpired(journal["Fence"]["Decision"])
        require(fenced.remote(t, node, commit=(*pair, "both", plans[node]), save=op["ID"]) == [2049, 4045],
                "partial client reset")


def check_source(t, work, op):
    old = op["Source"]
    source = t.exporter(op["ExportUID"])
    require(t.source_node() == (old["NodeUID"], "True") and source["metadata"]["uid"] == old["PodUID"]
            and source["status"]["podIP"] == op["SourceIP"] and source["spec"]["nodeName"] == "server-a",
            "changed source")
    returning.check_owner(work, "server-a")


def hardware(action, op):
    from disks import check_writer
    from power_loss import verify_guest
    import transfer as t

    work = Path(os.environ["TUNDRA_LAB"])
    directory = work / "e51"
    journal = json.loads((directory / "journal.json").read_text())
    old = op["Source"]
    require(operation(work, op["ID"], old["PodUID"], op["SourceIP"]) == op, "changed E51 pins")
    pod, digest = target(op, journal["RunID"], action == "attached")
    require(digest == journal["SpecDigest"], "workload digest changed")
    verify_guest(Path("/proc") / (work / "server-b/pid").read_text().strip(), work / "server-b")
    if action in ("owner", "cut"):
        if os.environ.get("TUNDRA_MANAGER_MODE") == "fast":
            # The fault injector already killed the pinned guest. Recheck the
            # exact attempt, process absence and both writer locks under flock.
            require(os.environ["SCENARIO"] == "controller" and json.loads((directory / "loss.json").read_text()) == op
                    and t.source_node() == (old["NodeUID"], "True")
                    and t.exporter(op["ExportUID"])["metadata"]["uid"] == old["PodUID"]
                    and not (Path("/proc") / (work / "server-a/pid").read_text().strip()).exists()
                    and not (work / "server-a/return.pid").exists(), "unconfirmed source isolation")
            unexpired(journal["Fence"]["Decision"])
            check_writer(work, False)
            print("E55 verified source loss and exclusive access to both disks", action)
            return
        check_source(t, work, op)
        if action == "cut":
            unexpired(journal["Fence"]["Decision"])
            stamps = t.cut_power()
            (directory / "cut.json").write_text(json.dumps(stamps))
            print("E51 power cut, pidfd exit and both disks released (ns)", stamps)
        return

    require(not (Path("/proc") / (work / "server-a/pid").read_text().strip()).exists()
            and not (work / "server-a/return.pid").exists(), "lost source isolation")
    if action == "attached":
        returning.check_owner(work, "server-b")
        require(pod["status"]["containerStatuses"][0]["containerID"] == (directory / "container").read_text(),
                "container identity changed")
        return
    check_writer(work, False)
    if action == "detached":
        return
    require(action in ("reset", "receipts", "start"), "unknown E51 action")
    require(qemu.plan_digest(journal["Plans"]) == journal["PlanDigest"],
            "unexpected client plan")
    if action == "reset":
        reset_clients(t, journal, json.loads((directory / "provider.json").read_text()), op)
        return
    qemu.verify_receipts(t, op, journal["Plans"])
    if action == "start":
        launch(t, work, journal, op)


if __name__ == "__main__":
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted" and os.environ.get("SCENARIO") in ("standard", "controller"),
            "requires the disposable E51 lab")
    sys.path.insert(0, "ci/granted")
    sys.path.insert(0, "lab28/ci/failover")
    try:
        hardware(sys.argv[1], json.load(sys.stdin))
    except qemu.UnsupportedImage as err:
        print(err, file=sys.stderr)
        sys.exit(42)
