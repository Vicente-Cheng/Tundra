"""E55. Lease suspicion is distinct from the lab's independent fence proof."""

import json
import os
from pathlib import Path
import time

import yaml

import fenced
from fixture import LAB, require, run, wait
import partition
import returning
from standard import GATE, POD, check_source, unexpired

SYSTEM = ("kubectl", "-n", "tundra-system")
EXPORT = "nfsexport/shared-files"


def start_probe(driver, pod):
    name = driver.name
    holder = pod["metadata"]["uid"]
    node = pod["spec"]["nodeName"]
    meta = {"name": name}
    if node == "server-a":
        objects = [
            {"apiVersion": "v1", "kind": "ServiceAccount", "metadata": meta},
            {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role", "metadata": meta,
             "rules": [{"apiGroups": ["coordination.k8s.io"], "resources": ["leases"],
                        "resourceNames": [name], "verbs": ["patch"]}]},
            {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding", "metadata": meta,
             "subjects": [{"kind": "ServiceAccount", "name": name, "namespace": "tundra-system"}],
             "roleRef": {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": name}}]
        for obj in objects:
            run(*SYSTEM, "create", "-f", "-", data=json.dumps(obj))
        lease = {"apiVersion": "coordination.k8s.io/v1", "kind": "Lease", "metadata": meta,
                 "spec": {"holderIdentity": holder, "leaseDurationSeconds": 7}}
        driver.lease_uid = run(*SYSTEM, "create", "-f", "-", "-o", "jsonpath={.metadata.uid}", data=json.dumps(lease))
        driver.source_uid = holder
    else:
        require(node == "server-b", "unexpected successor")
        patch = [{"op": "test", "path": "/metadata/uid", "value": driver.lease_uid},
                 {"op": "test", "path": "/spec/holderIdentity", "value": driver.source_uid},
                 {"op": "replace", "path": "/spec", "value": {"holderIdentity": holder, "leaseDurationSeconds": 7}}]
        run(*SYSTEM, "patch", "lease/" + name, "--type=json", "-p", json.dumps(patch))

    # Use the guest's actual API route so the E47 partition also stops renewals.
    # The exporter still has no token. Only this diskless probe can patch its Lease.
    image = yaml.safe_load(Path("ci/nlm/client.yaml").read_text())["spec"]["containers"][0]["image"]
    script = Path(__file__).with_name("heartbeat.py").read_text()
    observer = {"apiVersion": "v1", "kind": "Pod", "metadata": {"name": name + "-" + node, "labels": {"tundra-lab": "heartbeat"}},
                "spec": {"serviceAccountName": name, "nodeName": node, "hostNetwork": True,
                         "restartPolicy": "Never", "containers": [{
                             "name": "heartbeat", "image": image,
                             "securityContext": {"runAsUser": 65534, "allowPrivilegeEscalation": False,
                                                 "capabilities": {"drop": ["ALL"]}},
                             "command": ["python3", "-uc", script, name, driver.lease_uid, holder, pod["status"]["podIP"]]
                         }]}}
    run(*SYSTEM, "create", "-f", "-", data=json.dumps(observer))
    run(*SYSTEM, "wait", "--for=jsonpath={.spec.renewTime}", "lease/" + name, "--timeout=120s", timeout=130)


def expired(driver):
    obj = driver.export.get(EXPORT)
    status = obj["status"]
    ha = status["ha"]
    require(obj["metadata"]["uid"] == driver.export.uid and obj["metadata"]["generation"] == driver.generation
            and ha["leaseUID"] == driver.lease_uid and ha["journalUID"] == driver.uid
            and not ha.get("operationID"), "unexpected pin or premature transfer")
    return not status.get("endpoint") and any(
        c["type"] == "Ready" and c["status"] == "False" and c["reason"] == "HAHeartbeatExpired"
        for c in status["conditions"])


def partition_check(t, driver, probe, work):
    export = driver.export
    original = fenced.inspect_source(t, export)
    old, pins, pair, plans, uid = original
    with partition.disconnect():
        start = time.monotonic()
        wait(lambda: expired(driver), timeout=20, interval=0.2)
        print(f"E55 API partition detected after {time.monotonic() - start:.3f} s, drops {partition.drops()}")
        returning.check_owner(work, "server-a")
        require(t.source_node() == (uid, "True") and fenced.pin(export) == pins
                and partition.only_backend(export, export.binding, "server-a"), "live A changed")
        partition.marker(t)
        probe("busy")
        for node in fenced.CLIENTS:
            require(fenced.remote(t, node, read=pair) == plans[node], "partition reset a client")
        require(expired(driver) and "checkpoint.json" not in driver.journal()["data"], "premature enrollment")
        require(export.get("pod/" + POD)["spec"]["schedulingGates"] == [{"name": GATE}], "B admitted")
    export.ready()
    require(export.snapshot() == (export.binding, "server-a") and old["metadata"]["uid"] == driver.source_uid,
            "partition replaced the writer")
    print("E55 same writer recovered after API partition without a transfer")


def inject_loss(t, driver, directory, op):
    # Crash injection precedes enrollment. The detector must observe a missed
    # heartbeat before the adapter requests any transfer or changes routing.
    check_source(t, directory.parent, op)
    require(driver.export.get(EXPORT)["status"].get("endpoint") and driver.source_uid == op["Source"]["PodUID"],
            "primary not serving before cut")
    stamps = t.cut_power()
    (directory / "cut.json").write_text(json.dumps(stamps))
    wait(lambda: expired(driver), timeout=20, interval=0.2)
    observed = time.monotonic_ns()
    require(t.source_node() == (op["Source"]["NodeUID"], "True"), "missed fast detection window")
    require("checkpoint.json" not in driver.journal()["data"], "premature decision")
    (directory / "loss.json").write_text(json.dumps(op))
    return observed


def retire(t, op, proof, mark):
    # Only in this single-writer disposable VM lab, after the provider
    # independently verified process exit and exclusive access to both disks.
    source = op["Source"]
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted" and os.environ.get("SCENARIO") == "controller"
            and os.environ.get("TUNDRA_MANAGER_MODE") == "fast" and proof["Operation"] == op
            and proof["SourceIsolated"] and proof["DataExclusive"] and proof["StateExclusive"]
            and proof["Epoch"] == op["PreviousEpoch"] + 1, "missing exact fence proof")
    unexpired(proof)
    require(t.source_node() == (source["NodeUID"], "True"), "unexpected source node")
    patch = [{"op": "test", "path": "/metadata/uid", "value": source["NodeUID"]},
             {"op": "test", "path": "/metadata/labels/test.tundra.io~1disks", "value": "active"},
             {"op": "remove", "path": "/metadata/labels/test.tundra.io~1disks"}]
    t.k("patch", "node/server-a", "--type=json", "-p", json.dumps(patch))
    options = {"apiVersion": "v1", "kind": "DeleteOptions", "gracePeriodSeconds": 0,
               "preconditions": {"uid": source["PodUID"]}}
    run("kubectl", "delete", "--raw", f"/api/v1/namespaces/{LAB}/pods/standard-primary",
        "-f", "-", data=json.dumps(options))
    wait(lambda: t.exporter(op["ExportUID"]) is None, timeout=15, interval=0.2)
    mark("old Pod gone")
