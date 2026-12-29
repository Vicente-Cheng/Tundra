"""E51 and E53 through E55. Run Standard HA decisions against the disposable QEMU lab."""

from contextlib import nullcontext
from datetime import datetime, timedelta, timezone
import json
import os
import re
from pathlib import Path
import time
import uuid

from controller_ha import LABEL, writer
import fast
import fenced
import latency
from fixture import LAB, OTHER, require, wait
import partition
from provider import call, publish
import qemu
import stability
import supervised
from standard import GATE, POD, RUN, operation, target


def standby(t, export, run_id):
    # Keep this Pod outside the Service and ReplicaSet until A is gone.
    # The ordinary Deployment cannot tolerate B's taint or bypass the gate.
    t.k("taint", "node", "server-b", GATE + "=only:NoSchedule")
    if export.driver:
        export.create(writer(export.uid, POD, "server-b", run_id, export.driver.lease_uid))
        return
    template = export.get(export.server)["spec"]["template"]
    spec = template["spec"]
    spec.update(restartPolicy="Never", nodeSelector={"kubernetes.io/hostname": "server-b"},
                schedulingGates=[{"name": GATE}],
                tolerations=[{"key": GATE, "value": "only", "effect": "NoSchedule"}])
    spec["containers"][0]["env"] = [{"name": RUN, "value": run_id}]
    annotations = template["metadata"]["annotations"]
    annotations["controller.kubernetes.io/pod-deletion-cost"] = "1000"
    export.create({"apiVersion": "v1", "kind": "Pod", "metadata": {"name": POD, "annotations": annotations},
                   "spec": spec})


def adopt(t, export, old, op):
    # Give the original ReplicaSet exactly one gated replacement. Prefer this
    # Pod over an unscheduled duplicate and fail closed if adoption did not win.
    if export.driver:
        # No ReplicaSet exists. Select B only after the old backend disappears.
        t.k("patch", "pod/" + POD, "--type=json", "-p", json.dumps([
            {"op": "test", "path": "/metadata/uid", "value": op["Successor"]["PodUID"]},
            {"op": "add", "path": "/metadata/labels", "value": {LABEL: export.uid}}]))
        qemu.require_offline(t, op)
        return
    owner, = old["metadata"]["ownerReferences"]
    require(owner["kind"] == "ReplicaSet" and owner["controller"], "missing ReplicaSet")
    patch = [{"op": "test", "path": "/metadata/uid", "value": op["Successor"]["PodUID"]},
             {"op": "add", "path": "/metadata/labels", "value": old["metadata"]["labels"]}]
    t.k("patch", "pod/" + POD, "--type=json", "-p", json.dumps(patch))

    def sole_successor():
        items = export.get("pods", "-l", "storage.polr.io/export-uid=" + export.uid)["items"]
        require(all(not p["spec"].get("nodeName") for p in items), "early exporter")
        return (len(items) == 1 and items[0]["metadata"]["uid"] == op["Successor"]["PodUID"]
                and any(r.get("controller") and r["uid"] == owner["uid"]
                        for r in items[0]["metadata"].get("ownerReferences", [])))

    wait(sole_successor)
    qemu.require_offline(t, op)


def reject_substitution(t, start, version):
    def substitute(before, after):
        path = "/spec/containers/0/image"
        patch = [{"op": "test", "path": "/metadata/uid", "value": start["Writer"]["PodUID"]},
                 {"op": "test", "path": path, "value": before},
                 {"op": "replace", "path": path, "value": after}]
        t.k("patch", "pod/" + POD, "--type=json", "-p", json.dumps(patch))

    image = os.environ["TUNDRA_EXPORTER_IMAGE"]
    substitute(image, qemu.IMAGE)
    call("admit-standard", {"Version": version, "Start": start}, reject=True)
    substitute(qemu.IMAGE, image)
    status = call("observe", start["Operation"])
    require(status["Standard"]["RunID"] == "", "rejection consumed the grant")
    print("E51 same-UID substitution rejected with both disks detached")


def grace_summary(t, logs):
    require(t.check_grace(logs), "missing final grace report")
    line, = [row.split(t.GRACE, 1)[1].strip() for row in logs.splitlines() if t.GRACE in row]
    counts = re.fullmatch(r"(\d+) of (\d+) recorded client\(s\) told, (\d+) reclaim\(s\) granted, (\d+) refused", line)
    require(counts, "invalid grace report")
    return dict(zip(("Notified", "Recorded", "Granted", "Refused"), map(int, counts.groups())))


def exercise(t, export, control, original, probe):
    driver = export.driver
    experiment = driver.experiment if driver else "E51"
    scenario = "controller" if driver else "standard"
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted" and os.environ.get("SCENARIO") == scenario
            and export.ns == LAB and control.ns == OTHER, "disposable Standard HA lab required")
    work = Path(os.environ["TUNDRA_LAB"])
    directory = work / "e51"
    directory.mkdir(mode=0o700)
    enabled = os.environ.get("TUNDRA_SUPERVISED") == "true"
    if enabled:
        require(driver and driver.fast, "E57 requires fast detection")
        driver.experiment = experiment = "E57"
    with supervised.running(directory, driver) if enabled else nullcontext() as site:
        return transfer(t, export, control, original, probe, directory, experiment, site)


def transfer(t, export, control, original, probe, directory, experiment, site):
    driver, work = export.driver, directory.parent
    attempt, run_id = str(uuid.uuid4()), str(uuid.uuid4())
    standby(t, export, run_id)
    accelerated = driver and driver.fast
    if accelerated:
        stability.record("partition")
        partition_ms = fast.partition_check(t, driver, probe, work)
        stability.record("takeover", same_writer=True)
    old, pins, pair, plans, uid = fenced.inspect_source(t, export)
    other = (control.address, control.binding.pod)
    untouched = fenced.remote(t, "client-c", read=other)
    op = operation(work, attempt, old["metadata"]["uid"], pair[1])
    _, digest = target(op, run_id, False)
    expires = (datetime.now(timezone.utc) + timedelta(minutes=15)).strftime("%Y-%m-%dT%H:%M:%SZ")
    fence = {"Operation": op, "Decision": {"Ref": "hold/" + attempt, "Term": 1, "ExpiresAt": expires}}
    identity = {"Operation": op, "SpecDigest": digest, "PlanDigest": qemu.plan_digest(plans)}
    enrollment = {"Fence": fence, "Plans": plans, "RunID": run_id,
                  "SpecDigest": digest, "PlanDigest": identity["PlanDigest"]}
    t.k("exec", "holder", "--", "python3", "-c",
        "import os,sys; f=open('/data/committed','x'); f.write(sys.argv[1]); f.flush(); os.fsync(f.fileno())",
        attempt)
    if driver:
        driver.stop()
        enrollment["JournalUID"] = driver.uid
    if accelerated:
        detected = fast.inject_loss(t, driver, directory, op)
    if site:
        status = site.authorize(enrollment, identity)
    else:
        publish(directory, enrollment)
        call("enroll", op)
        if driver:
            driver.enrolled()
        call("fence", fence)
    start, exited, detached = json.loads((directory / "cut.json").read_text())
    require(start <= exited <= detached, "invalid power cut chronology")
    timing = {"power cut": 0}

    def mark(label, origin=start, stamp=None):
        timing[label] = ((stamp or time.monotonic_ns()) - origin) / 1e6
        print(f"{experiment} {label} at {timing[label]:.1f} ms after power cut")

    if accelerated:
        mark("disk locks released", start, detached)
        mark("heartbeat expired", start, detected)
        if not site:
            status = call("observe", op)
        mark("fence proof verified")
        fast.retire(t, op, status["Proof"], mark)
    else:
        mark("fenced", start, detached)
        call("observe", op)
        t.recover_dead_node(uid, old, mark)
    adopt(t, export, old, op)
    fenced.guard(t, export, pins)
    for node in fenced.CLIENTS:
        require(fenced.remote(t, node, read=pair) == plans[node], f"{node} changed plan")
    view = dict(identity, AdmissionClosed=True, BackendGone=True, ClientsPrepared=True)
    if site:
        granted = site.transfer(t, view, plans, mark)

        def advance(phase):
            site.observe(view, phase)
            mark(phase)
    else:
        granted, advance = manual_transfer(t, driver, view, plans, run_id, expires, experiment, mark)
    attaching = int((directory / "attaching").read_text())
    mark("attaching", start, attaching)
    for label in ("attached", "gate requested", "Pod Ready"):
        mark(label, start, int((directory / label).read_text()))
    export.refresh("server-b")
    wait(lambda: partition.only_backend(export, export.binding, "server-b"))
    pod, live = target(op, run_id, True)
    if accelerated:
        fast.assign(driver, pod)
    view["Start"] = {"Writer": op["Successor"], "StartRef": granted["StartRef"], "RunID": run_id,
                     "ProofRef": granted["ProofRef"], "PlanDigest": identity["PlanDigest"],
                     "SpecDigest": live, "Serving": True}
    advance("VerifyService")
    fenced.verify(t, export, pod, attempt, start, detached, attaching, mark, timing)
    probe("busy")
    partition.marker(t)
    require(fenced.pin(export) == pins, "storage changed")
    require(partition.only_backend(export, export.binding, "server-b"), "successor changed")
    qemu.check_receipts(t, op, plans)
    for node in fenced.CLIENTS:
        fenced.remote(t, node, read=(export.address, export.binding.pod))
        print(f"{experiment} {node} verified both live ClusterIP transports to B")
    require(fenced.remote(t, "client-c", read=other) == untouched, "control transport changed")
    view["Start"].update(Grace=grace_summary(t, t.k("logs", POD, "-c", "arcticwolf")),
                         RoutesVerified=True, PostGraceIO=True)
    advance("Available")
    if site:
        site.finish()
    if driver:
        driver.finish(run_id)
        mark("Ready")
    require(t.identity(export.uid) == original, "client or storage changed")
    if site:
        return (f"E57 resumed after supervisor loss without replay. First verified I/O at "
                f"{timing['first verified I/O']:.1f} ms and Ready at {timing['Ready']:.1f} ms after power loss.")
    if driver:
        summary = latency.summary(experiment, timing, driver.decisions)
        if accelerated:
            timing["API partition detected"] = partition_ms
            stability.record("lock checks", ms=timing, grace=view["Start"]["Grace"])
        return summary
    return (f"{experiment} first verified I/O {timing['first verified I/O']:.1f} ms after power loss, "
            f"{timing['first verified I/O'] - timing['fenced']:.1f} ms after fencing, "
            f"grace confirmed at {timing['grace confirmed']:.1f} ms after power loss")


def manual_transfer(t, driver, view, plans, run_id, expires, experiment, mark):
    op, digest = view["Operation"], view["SpecDigest"]
    # The manager consumes one versioned observation per decision.
    version = call("checkpoint", {})["Version"]

    def advance(phase, intent=""):
        nonlocal version
        if driver:
            result = driver.advance(version, view, phase, intent)
        else:
            result = call("advance", {"Version": version, "View": view})
        version = result["Version"]
        current = result["Transfer"]
        require((current["Phase"], result["Intent"]) == (phase, intent),
                f"unexpected policy result {current['Phase']} {current['Reason']}")
        mark(intent or phase)
        return current

    before = version
    advance("AwaitResets", "RequestResets")
    call("advance", {"Version": before, "View": view}, reject=True)
    # Deliberately discard the response. A fresh process must discover the
    # reservation on disk and recover the original receipts from both kernels.
    call("reset-standard", {"Version": version})
    mark("reset batch returned")
    saved = call("checkpoint", {})
    require(saved["ResetsReserved"] and saved["Transfer"]["Deadline"] == expires, "lost reservation")
    previous = saved["Version"]
    version = driver.resume(saved, mark) if driver else call("elect", {"Version": previous})["Version"]
    changed = not driver or driver.restart_manager
    require(version["Term"] == previous["Term"] + int(changed), "unexpected leadership term")
    # With a steady leader there is no previous term. Reject a future one.
    wrong_term = previous["Term"] if changed else version["Term"] + 1
    stale = dict(version, Term=wrong_term)
    if driver:
        call("reset-standard", {"Version": stale}, reject=True)
    else:
        call("advance", {"Version": stale, "View": view}, reject=True)
    call("reset-standard", {"Version": version}, reject=True)
    qemu.verify_receipts(t, op, plans)
    print(f"{experiment} term {version['Term']} recovered both reset receipts without replay")
    view.update(ResetsConfirmed=True, OldTransportsGone=True)
    request = advance("AwaitStart", "RequestStandardStart")["Approval"]
    require(request["Decision"]["Term"] == version["Term"], "stale approval")
    grant = {"Version": version, "Request": request}
    stale_request = dict(request, Decision=dict(request["Decision"], Term=wrong_term))
    call("grant-standard", dict(grant, Request=stale_request), reject=True)
    call("grant-standard", grant)
    call("grant-standard", grant)
    granted = advance("AwaitStart")
    launch = {"Operation": op, "Writer": op["Successor"], "SpecDigest": digest,
              "Ref": granted["StartRef"], "RunID": run_id}
    reject_substitution(t, launch, version)
    admission = {"Version": version, "Start": launch}
    call("admit-standard", admission)
    call("admit-standard", admission, reject=True)
    if not driver:
        version = call("elect", {"Version": version})["Version"]
        call("admit-standard", dict(admission, Version=version), reject=True)
        print(f"E51 term {version['Term']} observing the original run after leadership change")
    return granted, advance
