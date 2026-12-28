"""E48 hardware boundary. Called by the Go provider in the disposable lab."""

from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys

import fenced
import returning
from fixture import LAB, require, run

GATE = "test.tundra.io/recovery"
POD = "recovery-probe"
IMAGE = "busybox:1.37.0@sha256:adfef5f4800c15bc6e1abf1ea2c6545cf9b4584b28d35014f5b9cd9569b17cdb"


def plan_digest(plans):
    return hashlib.sha256(json.dumps(plans, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def get(*args):
    return json.loads(run("kubectl", "-n", LAB, "get", *args, "-o", "json"))


def probe(attempt):
    # This Pod cannot serve NFS. The ordinary Deployment does not tolerate
    # B's recovery taint, even after the disk label returns.
    disks = ("data", "state")
    return {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": POD}, "spec": {
        "nodeSelector": {"kubernetes.io/hostname": "server-b"},
        "tolerations": [{"key": GATE, "value": "only", "effect": "NoSchedule"}],
        "schedulingGates": [{"name": GATE}],
        "automountServiceAccountToken": False, "restartPolicy": "Never",
        "volumes": [{"name": d, "persistentVolumeClaim": {"claimName": d, "readOnly": True}} for d in disks],
        "containers": [{"name": "verify", "image": IMAGE,
                        "volumeMounts": [{"name": d, "mountPath": "/" + d, "readOnly": True} for d in disks],
                        "command": ["sh", "-ec", 'test "$(cat /data/committed)" = "$1"; '
                                    'for d in data state; do test -d "/$d"; '
                                    'grep -q " /$d ext4 ro," /proc/mounts; done; echo verified', "_", attempt]}]}}


def volume(work, disk):
    claim = get("pvc/" + disk)
    require(claim["status"]["phase"] == "Bound" and claim["spec"]["volumeName"] == "lab-" + disk
            and not claim["metadata"].get("deletionTimestamp"), "unexpected claim")
    image = work / disk
    identity = run("blkid", "-p", "-s", "UUID", "-o", "value", str(image))
    require(identity == (work / (disk + ".uuid")).read_text().strip(), "disk UUID changed")
    return {"ClaimUID": claim["metadata"]["uid"], "VolumeID": f"{image.stat().st_ino}/{identity}"}


def writer(work, node, pod_uid):
    obj = get("node/" + node)
    pid = int((work / node / "pid").read_text())
    instance = f"{(work / node / 'root.img').stat().st_ino}/{pid}/{obj['status']['nodeInfo']['bootID']}"
    return {"NodeUID": obj["metadata"]["uid"], "InstanceID": instance, "PodUID": pod_uid}


def operation(work, attempt, old_uid, old_ip, target_name=POD, provider_id="e48"):
    obj = get("nfsexport/shared-files")
    uid = obj["metadata"]["uid"]
    service = get("service/nfs-" + uid)
    target = get("pod/" + target_name)
    require(not target["metadata"].get("deletionTimestamp"), "probe deleting")
    return {"ProviderID": provider_id, "ClusterID": get("namespace/kube-system")["metadata"]["uid"],
            "ID": attempt, "ExportUID": uid, "Generation": obj["metadata"]["generation"],
            "ServiceUID": service["metadata"]["uid"], "ClusterIP": service["spec"]["clusterIP"],
            "ExportPath": obj["spec"]["exportPath"], "HandleKeyDigest": obj["status"]["handleKeyDigest"],
            "Data": volume(work, "data"), "State": volume(work, "state"),
            "Source": writer(work, "server-a", old_uid), "SourceIP": old_ip,
            "Successor": writer(work, "server-b", target["metadata"]["uid"]), "PreviousEpoch": 1}


class UnsupportedImage(RuntimeError):
    """Only the pinned verification image can consume this recovery grant."""


def check_probe(op, attached):
    pod = get("pod/" + POD)
    spec = pod["spec"]
    container, = spec["containers"]
    template = probe(op["ID"])["spec"]
    expected = template["containers"][0]
    require(pod["metadata"]["uid"] == op["Successor"]["PodUID"] and
            spec["nodeSelector"]["kubernetes.io/hostname"] == "server-b" and
            container["command"] == expected["command"] and
            spec["volumes"] == template["volumes"] and container["volumeMounts"] == expected["volumeMounts"] and
            not spec.get("initContainers") and not spec.get("ephemeralContainers") and not container.get("args"),
            "probe identity or access changed")
    require(any(t["key"] == GATE and t.get("value") == "only" and t["effect"] == "NoSchedule"
                for t in get("node/server-b")["spec"]["taints"]), "B lost its recovery taint")
    if attached:
        require(spec.get("nodeName") == "server-b" and pod["status"]["phase"] == "Succeeded",
                "probe did not complete on B")
    else:
        require(not spec.get("nodeName") and spec.get("schedulingGates") == [{"name": GATE}],
                "probe already admitted")
    if container["image"] != IMAGE:
        raise UnsupportedImage("the recovery grant cannot start this image")


def receipts(t, work, op):
    journal = json.loads((work / "e48/journal.json").read_text())
    plans = journal["Plans"]
    require(plan_digest(plans) == journal["Recovery"]["PlanDigest"], "reset plan changed")
    verify_receipts(t, op, plans)


def require_offline(t, op):
    pod = t.exporter(op["ExportUID"])
    require(not pod or not pod["spec"].get("nodeName"), "early exporter")
    slices = get("endpointslices", "-l", "kubernetes.io/service-name=nfs-" + op["ExportUID"])
    require(not any(s.get("endpoints") for s in slices["items"]), "backend still present")


def verify_receipts(t, op, plans):
    require_offline(t, op)
    check_receipts(t, op, plans)


def check_receipts(t, op, plans):
    require(set(plans) == set(fenced.CLIENTS), "incomplete client set")
    for node in fenced.CLIENTS:
        reply = fenced.remote(t, node, retrieve=op["ID"])
        require(reply == {"attempt": op["ID"], "service": op["ClusterIP"], "backend": op["SourceIP"],
                          "plan": plans[node], "closed": [2049, 4045]}, f"{node} missing or invalid receipt")
        require(fenced.remote(t, node, gone=plans[node]), f"{node} old socket survived")


def check_time(work, phase="Recovery"):
    request = json.loads((work / "e48/journal.json").read_text())[phase]
    for entry in (("Decision", "Proof") if phase == "Recovery" else ("Decision",)):
        require(datetime.now(timezone.utc) < datetime.fromisoformat(request[entry]["ExpiresAt"]),
                "expired recovery authority")


def hardware(action, op):
    from disks import check_writer
    from power_loss import verify_guest
    import transfer as t

    work = Path(os.environ["TUNDRA_LAB"])
    old = op["Source"]
    require(operation(work, op["ID"], old["PodUID"], op["SourceIP"]) == op, "changed operation pins")
    check_probe(op, action == "attached")
    verify_guest(Path("/proc") / (work / "server-b/pid").read_text().strip(), work / "server-b")
    if action in ("owner", "cut"):
        pod = t.exporter(op["ExportUID"])
        require(t.source_node()[0] == old["NodeUID"] and pod["metadata"]["uid"] == old["PodUID"]
                and pod["status"]["podIP"] == op["SourceIP"] and pod["spec"]["nodeName"] == "server-a",
                "writer changed")
        returning.check_owner(work, "server-a")
        if action == "cut":
            check_time(work, "Fence")
            print("E48 pidfd exit and disk release (ns)", t.cut_power())
        return

    require(not (Path("/proc") / (work / "server-a/pid").read_text().strip()).exists()
            and not (work / "server-a/return.pid").exists(), "source isolation lost")
    if action == "attached":
        returning.check_owner(work, "server-b")
        return
    check_writer(work, False)
    if action == "detached":
        return
    require(action in ("receipts", "attach"), "unknown hardware operation")
    receipts(t, work, op)
    if action == "attach":
        check_time(work)
        subprocess.run([sys.executable, "ci/failover/disks.py", "attach", "server-b"], check=True)
        returning.check_owner(work, "server-b")
        check_probe(op, False)
        check_time(work)
        patch = [{"op": "test", "path": "/metadata/uid", "value": op["Successor"]["PodUID"]},
                 {"op": "test", "path": "/spec/schedulingGates", "value": [{"name": GATE}]},
                 {"op": "remove", "path": "/spec/schedulingGates"}]
        t.k("patch", "pod/" + POD, "--type=json", "-p", json.dumps(patch))
        t.k("wait", "--for=jsonpath={.status.phase}=Succeeded", "pod/" + POD, "--timeout=90s", timeout=100)
        check_probe(op, True)
        require(t.k("logs", POD) == "verified", "missing read-only probe result")
        print("E48 verified committed data and both read-only mounts on B")


if __name__ == "__main__":
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted" and os.environ.get("SCENARIO") == "provider",
            "requires the disposable E48 lab")
    sys.path.insert(0, "ci/granted")
    sys.path.insert(0, "lab28/ci/failover")
    try:
        hardware(sys.argv[1], json.load(sys.stdin))
    except UnsupportedImage as err:
        print(err, file=sys.stderr)
        sys.exit(42)  # Reserved for an explicit image admission denial.
