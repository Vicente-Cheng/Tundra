"""E53 through E55 provider adapter. Only the deployed manager advances the policy."""

from datetime import datetime, timezone
import json
import os
from pathlib import Path
import threading
import time
import uuid

import fast
from fixture import LAB, require, run, wait
from provider import call, publish
import qemu
import returning
from standard import GATE, POD, RUN

SYSTEM = ("kubectl", "-n", "tundra-system")
EXPORT = "nfsexport/shared-files"
LABEL = "storage.polr.io/export-uid"
PRIMARY = "standard-primary"
CHECKPOINT = "checkpoint.json"


def now():
    return datetime.now(timezone.utc).isoformat()


def system_get(*args):
    return json.loads(run(*SYSTEM, "get", *args, "-o", "json"))


def leader():
    lease = system_get("lease/a01683fb.polr.io")
    owner = lease["spec"].get("holderIdentity", "")
    pods = system_get("pods", "-l", "app.kubernetes.io/name=tundra,app.kubernetes.io/instance=tundra")
    if len(pods["items"]) != 1:
        return None
    pod, = pods["items"]
    meta = pod["metadata"]
    if not owner.startswith(meta["name"] + "_") or meta.get("deletionTimestamp"):
        return None
    require(pod["spec"]["nodeName"] == "client-c" and
            "--standard-ha-namespace=tundra-system" in pod["spec"]["containers"][0]["args"],
            "unexpected manager configuration")
    return meta["uid"], owner


def writer(uid, name, node, run_id, lease_uid=None):
    # Bare Pods with no ReplicaSet and no automatic container restart.
    image = os.environ["TUNDRA_EXPORTER_IMAGE"]
    resource = "nfs-" + uid
    server = {"name": "arcticwolf", "image": image, "env": [{"name": RUN, "value": run_id}],
              "securityContext": {"runAsUser": 0, "allowPrivilegeEscalation": False,
                                  "capabilities": {"add": ["DAC_READ_SEARCH", "SETUID", "SETGID", "NET_BIND_SERVICE"]}},
              "startupProbe": {"tcpSocket": {"port": 2049}, "periodSeconds": 1, "failureThreshold": 60},
              "readinessProbe": {"tcpSocket": {"port": 4045}, "periodSeconds": 1},
              "volumeMounts": [{"name": "data", "mountPath": "/srv/export"},
                               {"name": "state", "mountPath": "/var/lib/arcticwolf"},
                               {"name": "config", "mountPath": "/etc/arcticwolf", "readOnly": True},
                               {"name": "key", "mountPath": "/run/secrets/arcticwolf", "readOnly": True}]}
    spec = {"restartPolicy": "Never", "automountServiceAccountToken": False,
            "nodeSelector": {"kubernetes.io/hostname": node},
            "initContainers": [{"name": "wait-for-routing", "image": image, "command": ["sleep", "3"],
                                "securityContext": {"runAsUser": 65534, "allowPrivilegeEscalation": False,
                                                    "capabilities": {"drop": ["ALL"]}}}],
            "containers": [server],
            "volumes": [{"name": d, "persistentVolumeClaim": {"claimName": d}} for d in ("data", "state")]
            + [{"name": "config", "configMap": {"name": resource}},
               {"name": "key", "secret": {"secretName": resource, "defaultMode": 0o400}}]}
    meta = {"name": name}
    if node == "server-b":
        spec.update(schedulingGates=[{"name": GATE}],
                    tolerations=[{"key": GATE, "value": "only", "effect": "NoSchedule"}])
    else:
        meta["labels"] = {LABEL: uid}
    pod = {"apiVersion": "v1", "kind": "Pod", "metadata": meta, "spec": spec}
    if lease_uid:
        meta["namespace"] = LAB
        return fast.render(pod, uid, lease_uid)
    return pod


def validate_decision(previous, current, phase, intent):
    version = previous["Version"]
    require(current["Version"] == dict(version, Revision=version["Revision"] + 1),
            "unexpected controller term or revision")
    transfer = current["Transfer"]
    require((transfer["Phase"], current["Intent"]) == (phase, intent),
            f"unexpected HA decision {transfer['Phase']} {transfer['Reason']}")
    for key in ("Operation", "Deadline", "PlanDigest", "SpecDigest"):
        require(transfer[key] == previous["Transfer"][key], f"changed {key}")
    require(current["ResetsReserved"] == previous["ResetsReserved"], "manager changed provider reservation")


class ControllerLab:
    reporter = None
    lease_uid = None

    def __init__(self):
        mode = os.environ["TUNDRA_MANAGER_MODE"]
        require(mode in ("restart", "steady", "fast"), "invalid manager mode")
        self.restart_manager = mode == "restart"
        self.decisions = {}
        self.fast = mode == "fast"
        self.experiment = {"restart": "E53", "steady": "E54", "fast": "E55"}[mode]

    def journal(self):
        record = system_get("configmap/" + self.name)
        require(record["metadata"]["uid"] == self.uid and not record["metadata"].get("deletionTimestamp"),
                "provider journal replaced")
        return record

    def publish(self, record, key, evidence):
        meta = record["metadata"]
        patch = {"metadata": {"uid": self.uid, "resourceVersion": meta["resourceVersion"]},
                 "data": {key: json.dumps(evidence)}}
        run(*SYSTEM, "patch", "configmap/" + self.name, "--type=merge", "-p", json.dumps(patch))

    def start(self, export):
        require(export.ns == LAB and os.environ["SCENARIO"] == "controller", "requires the controller lab")
        self.export = export
        self.manager = wait(leader)
        run(*export.k, "wait", "--for=jsonpath={.status.conditions[0].reason}=HAProviderPending",
            EXPORT, "--timeout=90s", timeout=100)
        obj = export.get(EXPORT)
        self.generation = obj["metadata"]["generation"]
        self.service = obj["status"]["ha"]["serviceUID"]
        export.uid = obj["metadata"]["uid"]
        self.name = "tundra-ha-" + export.uid
        self.uid = run(*SYSTEM, "create", "configmap", self.name, "-o", "jsonpath={.metadata.uid}")
        returning.check_owner(Path(os.environ["TUNDRA_LAB"]), "server-a")
        run_id = str(uuid.uuid4())
        if self.fast:
            fast.prepare(self)
        export.create(writer(export.uid, PRIMARY, "server-a", run_id, self.lease_uid))
        run(*export.k, "wait", "--for=condition=Ready", "pod/" + PRIMARY, "--timeout=180s", timeout=190)
        self.serve(PRIMARY, run_id)

    def serve(self, name, run_id):
        export = self.export
        export.server = "pod/" + name
        pod = export.get(export.server)
        if name == PRIMARY:
            work = Path(os.environ["TUNDRA_LAB"])
            owner = dict(ProviderID="e51", ClusterID=qemu.get("namespace/kube-system")["metadata"]["uid"],
                         JournalUID=self.uid, Source=qemu.writer(work, "server-a", pod["metadata"]["uid"]),
                         Data=qemu.volume(work, "data"), State=qemu.volume(work, "state"), PreviousEpoch=1)
            publish(work, {export.uid: owner}, "owners.json")
            print("Registered both backing volumes before publishing A", flush=True)
        if self.fast and name == PRIMARY:
            fast.assign(self, pod)
        uid = pod["metadata"]["uid"]
        container = pod["status"]["containerStatuses"][0]["containerID"]

        def report():
            current = export.get(export.server)
            status, = current["status"]["containerStatuses"]
            require(current["metadata"]["uid"] == uid and not current["metadata"].get("deletionTimestamp")
                    and status["containerID"] == container and status["ready"] and not status["restartCount"]
                    and current["spec"]["containers"][0]["env"] == [{"name": RUN, "value": run_id}],
                    "provider writer lost")
            self.publish(self.journal(), "serving.json",
                         dict(ExportUID=export.uid, Generation=self.generation, ServiceUID=self.service,
                              RunID=run_id, PodUID=uid, ContainerID=container, ObservedAt=now()))

        def refresh():
            try:
                while not self.done.wait(8):
                    report()
            except Exception as err:
                self.failure = err

        report()
        self.done, self.failure = threading.Event(), None
        self.reporter = threading.Thread(target=refresh, daemon=True)
        self.reporter.start()

    def stop(self):
        if self.reporter:
            self.done.set()
            self.reporter.join()
            self.reporter = None
            if self.failure:
                raise self.failure

    def confirm(self, checkpoint):
        version = checkpoint["Version"]
        phase = checkpoint["Transfer"]["Phase"]

        def observed():
            obj = self.export.get(EXPORT)
            status = obj["status"]
            ha = status["ha"]
            require(not status.get("endpoint") and not any(c["status"] == "True"
                    for c in status["conditions"] if c["type"] == "Ready"), "premature HA publication")
            require(ha["journalUID"] == self.uid and ha["serviceUID"] == self.service, "HA pins changed")
            return (ha.get("operationID") == version["OperationID"] and ha.get("phase") == phase
                    and ha.get("term") == str(version["Term"]) and ha.get("revision") == str(version["Revision"]))

        wait(observed, timeout=45, interval=0.2)
        require(not self.export.get("deployments")["items"], "ordinary Deployment bypassed provider")
        print(self.experiment, "manager confirmed", phase, version, flush=True)

    def enrolled(self):
        self.checkpoint = call("checkpoint", {})
        # The first status update withdraws the primary endpoint.
        wait(lambda: not self.export.get(EXPORT)["status"].get("endpoint"))
        self.confirm(self.checkpoint)

    def advance(self, version, view, phase, intent):
        old = self.checkpoint
        require(old["Version"] == version, "stale observation")
        record = self.journal()
        require(json.loads(record["data"][CHECKPOINT]) == old, "provider checkpoint changed")
        status = call("observe", view["Operation"])
        began = time.monotonic_ns()
        self.publish(record, "observation.json", dict(Version=version, ObservedAt=now(), View=view, Status=status))

        def consumed():
            data = self.journal()["data"]
            return "observation.json" not in data and json.loads(data[CHECKPOINT])

        result = wait(consumed, timeout=45, interval=0.2)
        elapsed = (time.monotonic_ns() - began) / 1e6
        validate_decision(old, result, phase, intent)
        self.decisions[intent or phase] = elapsed
        self.confirm(result)
        require(wait(leader) == self.manager, "untracked leadership change")
        require(call("checkpoint", {}) == result, "provider did not accept manager decision")
        self.checkpoint = result
        return result

    def resume(self, saved, mark):
        self.confirm(saved)
        require(saved["ResetsReserved"] and saved["Transfer"]["Phase"] == "AwaitResets", "wrong restart window")
        if not self.restart_manager:
            require(wait(leader) == self.manager, "unexpected manager change after resets")
            require(call("checkpoint", {}) == saved, "reset reservation changed")
            self.checkpoint = saved
            return saved["Version"]

        mark("manager restart requested")
        run(*SYSTEM, "rollout", "restart", "deployment/tundra")
        run(*SYSTEM, "rollout", "status", "deployment/tundra", "--timeout=150s", timeout=160)
        mark("manager rollout complete")
        replacement = wait(leader, interval=0.2)
        mark("new Lease holder observed")
        require(all(a != b for a, b in zip(self.manager, replacement)), "manager Pod or Lease holder unchanged")
        require(call("checkpoint", {}) == saved, "restart lost progress or repeated a reset")
        print("E53 manager Pod and Lease holder changed", self.manager, "->", replacement, flush=True)
        self.manager = replacement
        self.checkpoint = call("elect", {"Version": saved["Version"]})
        self.confirm(self.checkpoint)
        mark("new term confirmed")
        return self.checkpoint["Version"]

    def finish(self, run_id):
        self.serve(POD, run_id)
        self.export.ready()
        status = self.export.get(EXPORT)["status"]
        require(status["ha"]["phase"] == "Available" and status["endpoint"]["server"] == self.export.address,
                "controller did not restore the original endpoint")
        if self.fast:
            require(status["ha"]["leaseUID"] == self.lease_uid, "successor lost the pinned Lease")
        require(wait(leader) == self.manager, "manager changed before publication")
        print(self.experiment, "controller published the reserved run on the original ClusterIP", flush=True)
