"""Disposable E43/E44 waiter. Replace the entire lab snapshot in one nft transaction."""

import json
import subprocess
from dataclasses import dataclass
from ipaddress import IPv4Address, IPv4Network

TABLE = "tundra_callback_lab"
CLIENT = "192.168.241.1"


@dataclass(frozen=True)
class Binding:
    uid: str
    pod: str
    service: str

    def __post_init__(self):
        if (not self.uid or IPv4Address(self.pod) not in IPv4Network("10.42.0.0/16")
                or IPv4Address(self.service) not in IPv4Network("10.43.0.0/16")):
            raise ValueError("expected a Pod UID and distinct lab Pod and Service networks")


def rules(bindings, port, previous=None):
    for key in ("uid", "pod", "service"):
        if len({getattr(b, key) for b in bindings}) != len(bindings):
            raise ValueError(f"ambiguous {key}")
    if type(port) is not int or not 1024 <= port <= 65535:
        raise ValueError("invalid lockd port")
    table = f"ip {TABLE}"
    # Keep both hooks and conntrack active while withdrawing the last rule.
    # Dropping the entire table during a live handoff can reset its return path.
    if previous is None:
        commands = [
            f"create table {table}",
            f"add chain {table} callback {{ type nat hook input priority 100; policy accept; }}",
            f"add chain {table} observe {{ type filter hook input priority 110; policy accept; }}",
        ]
    else:
        commands = [f"flush chain {table} callback", f"flush chain {table} observe"]
        for i in range(previous):
            commands += [f"delete counter {table} translated{i}", f"delete counter {table} delivered{i}"]
    commands.append(f"add rule {table} observe ct state invalid return")
    for i, binding in enumerate(bindings):
        match = f'iifname "tundrabr0" ip daddr {CLIENT} tcp dport {port}'
        commands += [
            f"add counter {table} translated{i}",
            f"add counter {table} delivered{i}",
            f"add rule {table} callback {match} ip saddr {binding.pod} ct state new "
            f"counter name translated{i} snat to {binding.service}",
            f"add rule {table} observe {match} ct original ip saddr {binding.pod} "
            f"ip saddr {binding.service} tcp flags & (syn | ack) == syn counter name delivered{i}",
        ]
    return "\n".join(commands) + "\n"


def verify(counts, expected):
    for i, total in enumerate(expected):
        if counts[f"translated{i}"] != total or counts[f"delivered{i}"] < total:
            raise RuntimeError(f"wrong SNAT counters for binding {i}: {counts}")
        if total == 0 and counts[f"delivered{i}"]:
            raise RuntimeError("unexpected delivery to inactive binding")


class Policy:
    def __init__(self, prefix=("sudo",)):
        self.prefix = prefix
        self.previous = None

    def nft(self, *args, data=None):
        return subprocess.check_output([*self.prefix, "nft", *args], input=data, text=True, timeout=15)

    def apply(self, bindings, port):
        script = rules(bindings, port, self.previous)
        self.nft("-f", "-", data=script)
        self.previous = len(bindings)
        print("Installed callback snapshot", port, bindings, flush=True)

    def check(self, *expected):
        entries = json.loads(self.nft("-j", "list", "table", "ip", TABLE))["nftables"]
        counts = {item["counter"]["name"]: item["counter"]["packets"]
                  for item in entries if "counter" in item}
        print("SNAT counters", counts, flush=True)
        verify(counts, expected)

    def close(self):
        if self.previous is not None:
            self.nft("delete", "table", "ip", TABLE)
            if f"table ip {TABLE}" in self.nft("list", "tables").splitlines():
                raise RuntimeError("callback table survived cleanup")
            self.previous = None
            print("Verified callback table removal")
