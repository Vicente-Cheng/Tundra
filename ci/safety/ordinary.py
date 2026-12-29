"""E49 negative control. Characterize ordinary ArcticWolf startup without a recovery grant."""

from contextlib import contextmanager
from ipaddress import IPv4Address, IPv4Network
import json
import os
from pathlib import Path
import time
import uuid

import fenced
from fixture import LAB, OTHER, require, run, wait
from partition import only_backend

TABLE = "tundra_e49"
INCOMPLETE = "2 of 2 recorded client(s) told, 0 reclaim(s) granted, 0 refused"


@contextmanager
def delay_reclaim(address):
    """Block only the holder kernel's NLM path, before Service DNAT."""
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted"
            and os.environ.get("SCENARIO") == "ordinary"
            and IPv4Address(address) in IPv4Network("10.43.0.0/16"), "requires the disposable E49 lab")
    run("sudo", "nft", "-f", "-", data=f"""create table ip {TABLE}
add chain ip {TABLE} holder {{ type filter hook output priority -150; policy accept; }}
add rule ip {TABLE} holder ip daddr {address} tcp dport 4045 counter drop
""")
    try:
        yield
    finally:
        run("sudo", "nft", "delete", "table", "ip", TABLE)


def drops():
    rules = json.loads(run("sudo", "nft", "-j", "list", "table", "ip", TABLE))["nftables"]
    count, = [item["counter"]["packets"] for rule in rules if "rule" in rule
              for item in rule["rule"]["expr"] if "counter" in item]
    require(count > 0, "no holder NLM packets were dropped")
    return count


def incomplete(t, logs):
    summaries = [line.split(t.GRACE, 1)[1].strip() for line in logs.splitlines() if t.GRACE in line]
    if not summaries:
        return False
    t.check_clients(logs, "told of the restart at ")
    require(summaries == [INCOMPLETE] and "its lock is refused" not in logs,
            f"unexpected grace result {summaries}")
    return True


def holder_open(t):
    # Check the application, independently of the kernel's reclaim state.
    paths = t.k("exec", "holder", "--", "sh", "-ec",
                'test -e /tmp/held && test ! -e /tmp/release && test ! -e /tmp/released || exit 1; '
                'for fd in /proc/1/fd/*; do readlink "$fd"; done')
    require({"/data/flock", "/data/fcntl"} <= set(paths.splitlines()), "holder closed a descriptor")


def check_locks(t, pod, grace, held):
    raw = t.k("exec", pod, "-c", "arcticwolf", "--", "./target/release/arcticwolfctl",
              "--socket", "/tmp/admin.sock", "--json", "locks", "list")
    state = json.loads(raw)
    require(state["enabled"] is True and state["in_grace"] is grace and state["held"] == held
            and state["waiting"] == 0 and state["clients_left_out"] == 0,
            "unexpected or incomplete server lock state")
    print(f"Lock state on {pod}: in_grace={grace}, held={held}, waiting=0")


def ordinary_write(t, pod):
    # Use a new name on B's original CSI mount. Read the actual backing
    # volume from the guest so a cached client read cannot satisfy the test.
    key = str(uuid.uuid4())
    t.k("exec", "peer", "--", "python3", "-c",
        "import os,sys; v=sys.argv[1]; f=open('/data/'+v,'x'); f.write(v); f.flush(); os.fsync(f.fileno())",
        key, timeout=35)
    value = run(*t.worker_b(), "sudo", "cat", "/mnt/tundra-data/volume/" + key, timeout=10)
    require(value == key, "missing backing write")
    check_locks(t, pod, True, 0)
    print("E49 ordinary CSI write fsynced and read on the backing disk before grace ended")


def conflicting_locks(t, pod, service):
    # The pinned #28 probe on B uses a fresh mount to the successor Pod IP.
    # Its exit code alone cannot distinguish acquisition from exclusion.
    script = Path("lab28/ci/failover/fresh_peer.py").read_text()
    output = run(*t.worker_b(), "sudo", "python3", "-u", "-", str(IPv4Address(pod)), service,
                 data=script, timeout=60)
    print(output)
    require(output.splitlines() == [f"Fresh peer ACQUIRED {name} before holder release"
                                    for name in ("flock", "fcntl")], "unexpected exclusion result")


def exercise(t, export, control, original):
    require(os.environ.get("SCENARIO") == "ordinary" and export.ns == LAB and control.ns == OTHER,
            "unexpected fixture")
    other = (control.address, control.binding.pod)
    untouched = fenced.remote(t, "client-c", read=other)

    def mark(label, start, stamp=None):
        print(f"E49 {label} at {((stamp or time.monotonic_ns()) - start) / 1e6:.1f} ms")

    check_locks(t, export.server, False, 2)
    start, _ = fenced.fence_and_reset(t, export, control, "both", mark)
    with delay_reclaim(export.address):
        _, new = fenced.attach(t, export, start, mark)
        export.refresh("server-b")
        target = export.binding
        require(target.uid == new["metadata"]["uid"], "successor changed")

        def logs():
            return t.k("logs", new["metadata"]["name"], "-c", "arcticwolf")

        wait(lambda: only_backend(export, target, "server-b"))
        wait(lambda: logs().count(": told of the restart at ") >= 2)
        pod = new["metadata"]["name"]
        check_locks(t, pod, True, 0)
        ordinary_write(t, pod)
        wait(lambda: incomplete(t, logs()))
        print("E49", t.GRACE, INCOMPLETE, "holder NLM packets dropped", drops())
        check_locks(t, pod, False, 0)
        export.ready()
        require(t.identity(export.uid) == original, "client, storage or Service changed")
        holder_open(t)
        conflicting_locks(t, target.pod, export.address)
        holder_open(t)
        require(only_backend(export, target, "server-b") and t.identity(export.uid) == original,
                "backend or clients changed during the probe")
        require(fenced.remote(t, "client-c", read=other) == untouched, "control sockets changed")
