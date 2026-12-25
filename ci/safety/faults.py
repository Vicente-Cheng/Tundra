"""E46. Interrupt the lab transfer at phase boundaries on three Linux kernels."""

import json
import os
from pathlib import Path
import signal
import tempfile
import time
import traceback
import uuid

import fenced
from fixture import LAB, OTHER, require, wait

SCENARIOS = ("recover-ack", "lost-ack")
PORTS = list(fenced.PORTS["both"])


def interrupt(directory, previous, phase, work):
    """Each child reads its predecessor's file. Never retry a failed worker."""
    path = directory / phase
    pid = os.fork()
    if pid == 0:
        try:
            state = json.loads((directory / previous).read_text()) if previous else {}
            work(state)
            with path.open("x") as out:
                json.dump(state, out)
                out.flush()
                os.fsync(out.fileno())
            os.kill(os.getpid(), signal.SIGKILL)
        except BaseException:
            traceback.print_exc()
        os._exit(1)
    _, status = os.waitpid(pid, 0)
    require(os.waitstatus_to_exitcode(status) == -signal.SIGKILL and path.is_file(),
            f"{phase} worker failed before checkpoint")
    print(f"E46 {phase} worker {pid} killed after checkpoint", flush=True)


def pending(t, export):
    """Require evidence that the scheduler actually tried the replacement."""
    pod = t.exporter(export.uid)
    if not pod:
        return False
    require(not pod["spec"].get("nodeName") and not t.ready(pod), "early successor")
    for condition in pod["status"].get("conditions", []):
        if (condition["type"] == "PodScheduled" and condition["status"] == "False"
                and condition.get("reason") == "Unschedulable"):
            message = condition["message"]
            require("volume" in message.lower() and "affinity" in message.lower(),
                    "unexpected scheduling failure: " + message)
            print("E46 early successor blocked:", message, flush=True)
            return True
    return False


def complete(state):
    return (state["acks"].get("client-c") == PORTS and
            state["acks"].get("server-b") == {
                "attempt": state["attempt"], "service": state["pair"][0], "backend": state["pair"][1],
                "plan": state["plans"]["server-b"], "closed": PORTS})


def transfer(t, export, control, scenario):
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted" and scenario in SCENARIOS
            and export.ns == LAB and control.ns == OTHER, "requires the disposable E46 lab")
    other = [control.address, control.binding.pod]

    def observe_control():
        require(control.snapshot() == (control.binding, "server-b"), "control exporter changed")
        return {node: fenced.remote(t, node, read=other) for node in fenced.CLIENTS}

    def hold(s):
        s["attempt"] = str(uuid.uuid4())
        t.k("exec", "holder", "--", "python3", "-c",
            "import os,sys; f=open('/data/committed','x'); f.write(sys.argv[1]); f.flush(); os.fsync(f.fileno())",
            s["attempt"])
        old, s["pin"], s["pair"], s["plans"], s["source"] = fenced.inspect_source(t, export)
        s["old"] = old["metadata"]["uid"]
        require(all(a != b for a, b in zip(other, s["pair"])), "overlapping control export")
        s["control"] = observe_control()
        s["timing"] = {}

    def clock(s):
        def mark(label, start, stamp=None):
            elapsed = ((stamp or time.monotonic_ns()) - start) / 1e6
            s["timing"][label] = elapsed
            print(f"E46 {label} at {elapsed:.1f} ms", flush=True)
        return mark

    def fence(s):
        old = t.exporter(export.uid)
        require(t.ready(old) and old["metadata"]["uid"] == s["old"] and
                t.source_node() == (s["source"], "True") and fenced.pin(export) == tuple(s["pin"]),
                "source changed during Hold")
        s["start"], s["detached"] = fenced.release_source(t, export, old, tuple(s["pin"]), s["source"], clock(s))

    def guard(s):
        fenced.guard(t, export, tuple(s["pin"]))
        require(observe_control() == s["control"], "control sockets changed")

    def prepare(s):
        wait(lambda: pending(t, export))
        guard(s)
        for node in fenced.CLIENTS:
            require(fenced.remote(t, node, read=s["pair"]) == s["plans"][node], f"{node} plan changed")
        s["acks"] = {}

    def reset(s):
        for node in fenced.CLIENTS:
            guard(s)
            options = {"save": s["attempt"]} if node == "server-b" and scenario == "recover-ack" else {}
            closed = fenced.remote(t, node, commit=(*s["pair"], "both", s["plans"][node]), **options)
            require(closed == PORTS, f"{node} incomplete reset")
            print(f"E46 {node} kernel acknowledged {closed}", flush=True)
            if node == "client-c":
                s["acks"][node] = closed
            # Deliberately lose B's delivery before the coordinator checkpoint.
        clock(s)("both clients reset", s["start"])

    def verify_detached(s):
        guard(s)
        for node in fenced.CLIENTS:
            require(fenced.remote(t, node, gone=s["plans"][node]), f"original socket survived on {node}")

    def reclaim(s):
        verify_detached(s)
        require(not complete(s), "unexpected receipt before redelivery")
        wait(lambda: pending(t, export))
        saved = fenced.remote(t, "server-b", retrieve=s["attempt"])
        print("E46 B receipt retrieved:", saved, flush=True)
        if saved is None:
            require(scenario == "lost-ack", "missing saved receipt")
            s["blocked"] = True
            return
        s["acks"]["server-b"] = saved
        require(complete(s) and scenario == "recover-ack", "unexpected or mismatched receipt")
        verify_detached(s)
        s["attaching"], new = fenced.attach(t, export, s["start"], clock(s))
        s["successor"] = new["metadata"]["uid"]

    def resume(s):
        new = t.exporter(export.uid)
        require(t.ready(new) and new["metadata"]["uid"] == s["successor"], "replacement changed")
        fenced.verify(t, export, new, s["attempt"], s["start"], s["detached"], s["attaching"], clock(s), s["timing"])
        require(observe_control() == s["control"], "control sockets changed after transfer")

    with tempfile.TemporaryDirectory() as directory:
        root = Path(directory)
        interrupt(root, None, "Hold", hold)
        interrupt(root, "Hold", "Fence", fence)
        interrupt(root, "Fence", "Prepare", prepare)
        interrupt(root, "Prepare", "Reset", reset)
        if scenario == "lost-ack":
            interrupt(root, "Reset", "Blocked", reclaim)
            s = json.loads((root / "Blocked").read_text())
            require(s.get("blocked") and "attaching" not in s, "missing receipt allowed transfer")
            verify_detached(s)
            require(pending(t, export), "lost pending successor")
            return None
        interrupt(root, "Reset", "Reclaim", reclaim)
        interrupt(root, "Reclaim", "Resume", resume)
        s = json.loads((root / "Resume").read_text())
        require(complete(s) and s["successor"] == t.exporter(export.uid)["metadata"]["uid"],
                "lost evidence after Resume")
        print("E46 recovery timings (ms)", s["timing"], flush=True)
        return s["timing"]
