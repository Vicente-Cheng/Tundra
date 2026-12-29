"""E62. Read the deployed agent's reconnect set and the holder's live flows."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
import json
from pathlib import Path
import re
import sys
from threading import Event

from agent import ID
import fenced
from fixture import require, run, wait

sys.path.append(str(Path(__file__).resolve().parents[1] / "state"))
from mitigation import DEFAULT
from reconnect import mappings

TABLE = "tundra_auto_" + ID


def parse(table):
    require(f"table ip {TABLE} {{" in table and "set services {" in table
            and "ct timeout reconnect {" in table and re.search(r"syn_sent\s*:\s*5s?\s*}", table)
            and "hook output priority -150;" in table, "unexpected managed timeout table")
    rule, = [line for line in table.splitlines() if "counter packets" in line]
    require("ip daddr @services tcp dport 2049 " in rule and 'ct timeout set "reconnect"' in rule
            and re.search(r"ct state (?:0x8|new) tcp flags ", rule)
            and 'comment "Tundra managed NFS SYN timeout v1"' in rule, "unexpected reconnect rule")
    members = set(re.findall(r"([\d.]+) expires ", table))
    require(members == set(re.findall(r"\b(?:\d+\.){3}\d+\b", table)), "unexpected set element")
    return members, int(re.search(r"counter packets (\d+)", rule)[1])


def read():
    require(DEFAULT.read_text().strip() == "120", "host SYN_SENT default changed")
    return parse(run("sudo", "-n", "nft", "-n", "list", "table", "ip", TABLE, timeout=5))


def expect(*exports):
    expected = {e.address for e in exports}
    require(len(expected) == len(exports), "overlapping ClusterIPs")
    wait(lambda: f"table ip {TABLE}" in run("sudo", "-n", "nft", "list", "tables").splitlines(), timeout=20)
    wait(lambda: read()[0] == expected, timeout=20, interval=.5)
    print("E62 managed ClusterIPs", sorted(expected), flush=True)


def sample(stop, target, control, before):
    count, previous, pending = 0, before, {}
    while True:
        members, hits = read()
        require(members == {target, control}, f"unexpected managed ClusterIPs during transfer: {members}")
        require(hits >= previous, "agent counter reset during transfer")
        previous = hits
        rows = run("sudo", "-n", "conntrack", "-L", "-f", "ipv4", "-p", "tcp",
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
def observe(t, export, control):
    """Bound counter evidence by established CSI sockets on both sides of the move."""
    expect(export, control)
    target, other = export.address, control.address
    old = export.binding.pod
    pins = fenced.pin(export), fenced.pin(control)

    def sockets(service, pod):
        return fenced.remote(t, "client-c", read=(service, pod))

    original = sockets(target, old)
    untouched = sockets(other, control.binding.pod)
    members, before = read()
    require(members == {target, other}, "missing initial membership")
    stop = Event()
    with ThreadPoolExecutor(max_workers=1) as pool:
        task = pool.submit(sample, stop, target, other, before)
        try:
            yield
        finally:
            stop.set()
        samples, last, pending = task.result()
    current = t.exporter(export.uid)
    require(t.ready(current) and current["spec"]["nodeName"] == "server-b", "missing successor on B")
    new = current["status"]["podIP"]
    members, after = read()
    require(members == {target, other} and samples > 1 and after >= last, "incomplete transfer observations")
    validate(before, after, pending, old, new)
    require((fenced.pin(export), fenced.pin(control)) == pins, "export or volume changed")
    successor = sockets(target, new)
    require(sockets(other, control.binding.pod) == untouched, "control transport changed")
    require({row[-1] for row in original}.isdisjoint(row[-1] for row in successor),
            "old holder socket survived transfer")
    evidence = dict(target=target, control=other, old=old, new=new, samples=samples,
                    hits=after - before, pending_s=pending)
    print("E62 transfer", json.dumps(evidence), flush=True)
