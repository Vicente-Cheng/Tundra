"""E47. Lose A's API path while both NFS clients can still reach its exporter."""

from contextlib import contextmanager
from ipaddress import IPv4Address, IPv4Network
import json
import os
from pathlib import Path
import time
import uuid

import fenced
from fixture import LAB, OTHER, require, run, wait
import returning

SCENARIOS = ("heal", "return")
TABLE = "tundra_e47"


@contextmanager
def disconnect(pod=None):
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted", "disposable runner required")
    sources = "192.168.241.2"
    if pod:
        # Include the exact writer in case the CNI preserves the Pod source.
        ip = IPv4Address(pod)
        require(ip in IPv4Network("10.42.0.0/16"), "unexpected writer Pod address")
        sources = f"{{ {sources}, {ip} }}"
    # One private guest and the lab API port only. Keep SSH, NFS and NLM
    # reachable. The table is created exclusively and removed on every exit.
    run("sudo", "nft", "-f", "-", data=f"""create table ip {TABLE}
add chain ip {TABLE} api {{ type filter hook input priority -10; policy accept; }}
add rule ip {TABLE} api iifname "tundrabr0" ip saddr {sources} ip daddr 192.168.241.1 tcp dport 6443 counter drop
""")
    try:
        yield
    finally:
        run("sudo", "nft", "delete", "table", "ip", TABLE)


def drops():
    rules = json.loads(run("sudo", "nft", "-j", "list", "table", "ip", TABLE))["nftables"]
    count, = [item["counter"]["packets"] for rule in rules if "rule" in rule
              for item in rule["rule"]["expr"] if "counter" in item]
    require(count > 0, "no API traffic was dropped")
    return count


def marker(t):
    # Both operations use the existing CSI mounts. A fresh name prevents a
    # cached read on B from satisfying the check after the API partition.
    key = str(uuid.uuid4())
    t.k("exec", "holder", "--", "python3", "-c",
        "import os,sys; v=sys.argv[1]; f=open('/data/'+v,'x'); f.write(v); f.flush(); os.fsync(f.fileno())",
        key, timeout=45)
    require(t.k("exec", "peer", "--", "cat", "/data/" + key, timeout=45) == key, "peer missed fresh write")
    print("E47 holder fsync and peer read confirmed", key, flush=True)


def check_paths(t, active, retired=None):
    # The fixture pins both addresses to Pods of this export. A successful
    # connection to the active backend is mandatory from each client.
    script = """
import errno, socket, sys
for port in (2049, 4045):
    with socket.create_connection((sys.argv[1], port), timeout=3):
        pass
    if len(sys.argv) == 3:
        try:
            with socket.create_connection((sys.argv[2], port), timeout=3):
                raise RuntimeError(f"old exporter still accepts TCP {port}")
        except TimeoutError:
            pass
        except OSError as error:
            if error.errno not in (errno.ECONNREFUSED, errno.EHOSTUNREACH):
                raise
"""
    for node in fenced.CLIENTS:
        ssh = [] if node == "client-c" else t.worker_b()
        run(*ssh, "python3", "-", active, *([retired] if retired else []), data=script, timeout=20)
        print(f"E47 {node} reached {active} on TCP 2049 and 4045, retired={retired}", flush=True)


def only_backend(export, binding, node):
    require(export.snapshot() == (binding, node), "unexpected active exporter")
    slices = export.get("endpointslices", "-l", "kubernetes.io/service-name=nfs-" + export.uid)
    endpoints = [ep for item in slices["items"] for ep in item.get("endpoints", [])]
    return (len(endpoints) == 1 and endpoints[0].get("addresses") == [binding.pod]
            and endpoints[0].get("targetRef", {}).get("uid") == binding.uid
            and endpoints[0].get("conditions", {}).get("ready") is True)


def check_live_source(t, export, source, work):
    old, original, pair, plans, uid = source
    require(t.source_node() == (uid, "Unknown") and fenced.pin(export) == original,
            "lost the original partitioned node or storage")
    pod = t.exporter(export.uid)
    require(pod and pod["metadata"]["uid"] == old["metadata"]["uid"]
            and not pod["metadata"].get("deletionTimestamp"), "original exporter was replaced")
    returning.check_owner(work, "server-a")
    for node in fenced.CLIENTS:
        require(fenced.remote(t, node, read=pair) == plans[node], f"{node} changed transports during partition")


def bring_back(t, export, work, uid, before):
    active, node = export.snapshot()
    require(node == "server-b" and active.pod != export.binding.pod, "missing successor on B")
    returning.reboot(work)
    boot = returning.rejoin(work)
    wait(lambda: returning.returned(export.get("node/server-a"), uid, before, boot), timeout=240)
    print(f"E47 A rejoined Ready, same Node {uid}, boot {before} -> {boot}", flush=True)
    # Remove the temporary shutdown taint. The old node must still be unable
    # to take over. The storage label and both disks belong only to B.
    t.k("taint", "node", "server-a", "node.kubernetes.io/out-of-service:NoExecute-")
    wait(lambda: only_backend(export, active, "server-b"))
    require(t.k("get", "nodes", "-l", "test.tundra.io/disks", "-o", "name") == "node/server-b",
            "unexpected disk assignment")
    returning.check_guest(work)
    check_paths(t, active.pod, export.binding.pod)
    marker(t)
    require(only_backend(export, active, "server-b"), "backend changed after A returned")


def exercise(t, export, control, scenario, probe):
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted" and scenario in SCENARIOS
            and export.ns == LAB and control.ns == OTHER, "requires the disposable E47 lab")
    work = Path(os.environ["TUNDRA_LAB"])
    source = fenced.inspect_source(t, export)
    uid = source[-1]
    before = export.get("node/server-a")["status"]["nodeInfo"]["bootID"]
    check_paths(t, export.binding.pod)
    started = time.monotonic()
    with disconnect():
        wait(lambda: t.source_node() == (uid, "Unknown"), timeout=120)
        elapsed = time.monotonic() - started
        print(f"E47 A Ready=Unknown after {elapsed:.2f} s, {drops()} API packets dropped", flush=True)
        check_live_source(t, export, source, work)
        marker(t)
        probe("busy")
        check_live_source(t, export, source, work)
        print("E47 A still serves both original clients while Unknown", flush=True)
        if scenario == "return":
            # Preserve the pre-partition snapshot. Only verified VM exit and
            # release of both writers allow resets and transfer to B.
            timing = fenced.transfer(t, export, control, "both", source=source)
    if scenario == "heal":
        wait(lambda: t.source_node() == (uid, "True"), timeout=180)
        require(export.get("node/server-a")["status"]["nodeInfo"]["bootID"] == before,
                "A rebooted during a network-only interruption")
        export.ready()
        wait(lambda: only_backend(export, export.binding, "server-a"))
        returning.check_owner(work, "server-a")
        marker(t)
        return f"E47 A served I/O while Unknown after {elapsed:.2f} s and healed without transfer"
    bring_back(t, export, work, uid, before)
    return (f"E47 A isolated after {elapsed:.2f} s, first verified I/O {timing['first verified I/O']:.1f} ms "
            "after power cut, A rejoined without disks or exporter")
