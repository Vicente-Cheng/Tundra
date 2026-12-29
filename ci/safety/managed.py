"""E62 and E63. Observe each client kernel independently during the same transfer."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack, contextmanager
from dataclasses import dataclass
import hashlib
import json
from pathlib import Path
import re
import sys
from threading import Event

from agent import ID
import fenced
import peer_io
from fixture import require, run, wait

sys.path.append(str(Path(__file__).resolve().parents[1] / "state"))
from mitigation import DEFAULT
from reconnect import mappings

TABLE = "tundra_auto_" + ID
PEER_TABLE = "tundra_auto_" + hashlib.sha256(b"tundra-system/tundra-peer").hexdigest()[:12]


@dataclass(frozen=True)
class Client:
    node: str
    table: str
    ssh: tuple = ()


HOLDER = Client("client-c", TABLE)


def clients(t, mode):
    require(mode in ("", "true", "both"), "invalid reconnect monitor")
    if mode == "both":
        return HOLDER, Client("server-b", PEER_TABLE, tuple(t.worker_b()))
    return (HOLDER,) if mode else ()


def parse(table, name=TABLE):
    require(f"table ip {name} {{" in table and "set services {" in table
            and "ct timeout reconnect {" in table and re.search(r"syn_sent\s*:\s*5s?\s*}", table)
            and "hook output priority -150;" in table, "unexpected managed timeout table")
    rule, = [line for line in table.splitlines() if "counter packets" in line]
    require("ip daddr @services tcp dport 2049 " in rule and 'ct timeout set "reconnect"' in rule
            and re.search(r"ct state (?:0x8|new) tcp flags ", rule)
            and 'comment "Tundra managed NFS SYN timeout v1"' in rule, "unexpected reconnect rule")
    members = set(re.findall(r"([\d.]+) expires ", table))
    require(members == set(re.findall(r"\b(?:\d+\.){3}\d+\b", table)), "unexpected set element")
    return members, int(re.search(r"counter packets (\d+)", rule)[1])


def read(client):
    # Keep the sysctl and table read in the same host namespace.
    output = run(*client.ssh, "sudo", "-n", "sh", "-se", timeout=10,
                 data=f"cat {DEFAULT}\nnft -n list table ip {client.table}\n")
    default, table = output.split("\n", 1)
    require(default == "120", f"{client.node} SYN_SENT default changed")
    return parse(table, client.table)


def expect(nodes, *exports):
    expected = {e.address for e in exports}
    require(len(expected) == len(exports), "overlapping ClusterIPs")
    for client in nodes:
        wait(lambda: f"table ip {client.table}" in
             run(*client.ssh, "sudo", "-n", "nft", "list", "tables", timeout=10).splitlines(), timeout=20)
        wait(lambda: read(client)[0] == expected, timeout=20, interval=.5)
        print(client.node, "managed ClusterIPs", sorted(expected), flush=True)


def sample(stop, target, control, before, client=HOLDER):
    count, previous, pending = 0, before, {}
    while True:
        members, hits = read(client)
        require(members == {target, control}, f"unexpected managed ClusterIPs during transfer: {members}")
        require(hits >= previous, "agent counter reset during transfer")
        previous = hits
        rows = run(*client.ssh, "sudo", "-n", "conntrack", "-L", "-f", "ipv4", "-p", "tcp",
                   "-d", target, "--dport", "2049", timeout=5)
        mappings(rows, target, pending)
        count += 1
        if stop.wait(.5):
            return count, previous, pending


def validate(before, after, pending, old, new):
    require(old != new, "writer address was reused")
    require(after > before, "no managed SYN during transfer")
    require(all(0 <= seconds <= 5 for seconds in pending.values()),
            f"unexpected target SYN_SENT lifetime: {pending}")


@contextmanager
def observe(t, export, control, nodes, probe):
    expect(nodes, export, control)
    with ExitStack() as stack:
        for client in nodes:
            stack.enter_context(monitor(t, export, control, client))
        if len(nodes) == 2:
            stack.enter_context(peer_io.measure(t, export))
        yield
        if len(nodes) == 2:
            # Exercise the original NLM socket on B before checking its new cookie.
            probe("busy")


@contextmanager
def monitor(t, export, control, client):
    """Bound counter evidence by established CSI sockets on both sides of the move."""
    target, other = export.address, control.address
    old = export.binding.pod
    pins = fenced.pin(export), fenced.pin(control)

    def sockets(service, pod):
        return fenced.remote(t, client.node, read=(service, pod))

    original = sockets(target, old)
    untouched = sockets(other, control.binding.pod)
    members, before = read(client)
    require(members == {target, other}, "missing initial membership")
    stop = Event()
    with ThreadPoolExecutor(max_workers=1) as pool:
        task = pool.submit(sample, stop, target, other, before, client)
        try:
            yield
        finally:
            stop.set()
        samples, last, pending = task.result()
    current = t.exporter(export.uid)
    require(t.ready(current) and current["spec"]["nodeName"] == "server-b", "missing successor on B")
    new = current["status"]["podIP"]
    members, after = read(client)
    require(members == {target, other} and samples > 1 and after >= last, "incomplete transfer observations")
    validate(before, after, pending, old, new)
    require((fenced.pin(export), fenced.pin(control)) == pins, "export or volume changed")
    successor = sockets(target, new)
    require(sockets(other, control.binding.pod) == untouched, "control transport changed")
    require({row[-1] for row in original}.isdisjoint(row[-1] for row in successor),
            f"old {client.node} socket survived transfer")
    evidence = dict(node=client.node, target=target, control=other, old=old, new=new, samples=samples,
                    hits=after - before, pending_s=pending)
    print("Managed transfer", json.dumps(evidence), flush=True)
