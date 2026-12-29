"""E55. Lease suspicion is distinct from the lab's independent fence proof."""

import json
import os
from pathlib import Path
from string import Template
import time

import yaml

import fenced
from fixture import LAB, require, run, wait
import partition
import returning
from standard import GATE, POD, check_source, unexpired

SYSTEM = ("kubectl", "-n", "tundra-system")
EXPORT = "nfsexport/shared-files"


def prepare(driver):
    name = driver.name
    meta = {"name": name}
    # The writer account lives in the writer namespace. Its only grant
    # in the release namespace is patch on this particular export Lease.
    run("kubectl", "-n", LAB, "create", "serviceaccount", name)
    objects = [
        {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "Role", "metadata": meta,
         "rules": [{"apiGroups": ["coordination.k8s.io"], "resources": ["leases"],
                    "resourceNames": [name], "verbs": ["patch"]}]},
        {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding", "metadata": meta,
         "subjects": [{"kind": "ServiceAccount", "name": name, "namespace": LAB}],
         "roleRef": {"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": name}}]
    for obj in objects:
        run(*SYSTEM, "create", "-f", "-", data=json.dumps(obj))
    lease = {"apiVersion": "coordination.k8s.io/v1", "kind": "Lease", "metadata": meta,
             "spec": {"leaseDurationSeconds": 7}}
    created = json.loads(run(*SYSTEM, "create", "-f", "-", "-o", "json", data=json.dumps(lease)))
    driver.lease_uid = created["metadata"]["uid"]
    driver.initial_version = created["metadata"]["resourceVersion"]


def add_sidecar(spec, uid, lease_uid):
    template = Template(Path("examples/standard-ha/heartbeat.yaml").read_text())
    fragment = yaml.safe_load(template.substitute(
        HEARTBEAT_ACCOUNT="tundra-ha-" + uid, TUNDRA_IMAGE=os.environ["TUNDRA_SIDECAR_IMAGE"],
        LEASE_NAMESPACE="tundra-system", EXPORT_UID=uid, LEASE_UID=lease_uid))
    sidecar, = fragment.pop("initContainers")
    # Use the same API address as the guest agent for the partition test.
    sidecar["env"].extend([{"name": "KUBERNETES_SERVICE_HOST", "value": "192.168.241.1"},
                           {"name": "KUBERNETES_SERVICE_PORT", "value": "6443"}])
    sidecar["imagePullPolicy"] = "Never"
    spec["initContainers"].append(sidecar)
    spec["volumes"].extend(fragment.pop("volumes"))
    spec.update(fragment)


def assign(driver, pod):
    holder = pod["metadata"]["uid"]
    node = pod["spec"]["nodeName"]
    if node == "server-a":
        driver.source_uid = holder
        guard = {"op": "test", "path": "/metadata/resourceVersion", "value": driver.initial_version}
    else:
        require(node == "server-b", "unexpected successor")
        guard = {"op": "test", "path": "/spec/holderIdentity", "value": driver.source_uid}
    patch = [{"op": "test", "path": "/metadata/uid", "value": driver.lease_uid}, guard,
             {"op": "replace", "path": "/spec", "value": {"holderIdentity": holder, "leaseDurationSeconds": 7}}]
    run(*SYSTEM, "patch", "lease/" + driver.name, "--type=json", "-p", json.dumps(patch))
    run(*SYSTEM, "wait", "--for=jsonpath={.spec.renewTime}", "lease/" + driver.name, "--timeout=30s", timeout=40)
    status, = [c for c in pod["status"]["initContainerStatuses"] if c["name"] == "heartbeat"]
    require(status["ready"] and "running" in status["state"] and not status["restartCount"],
            "heartbeat sidecar unavailable or restarted")
    print(f"E55 native heartbeat renewed the pinned Lease on {node} for Pod {holder}", flush=True)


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
    with partition.disconnect(export.binding.pod):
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
