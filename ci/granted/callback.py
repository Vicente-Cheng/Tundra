"""E42-D only. Run over SSH inside the disposable waiter VM."""

from ipaddress import IPv4Address, IPv4Network
import json
import os
from pathlib import Path
import subprocess
import sys

TABLE = "tundra_e42_callback"
WAITER = "192.168.241.3"
CONTROL = "192.168.241.1"


def rules(pod, service, port):
    pod, service, port = IPv4Address(pod), IPv4Address(service), int(port)
    if (pod not in IPv4Network("10.42.0.0/16") or service not in IPv4Network("10.43.0.0/16")
            or not 1024 <= port <= 65535):
        raise ValueError("expected lab Pod, ClusterIP and dynamic lockd port")
    # Apply SNAT after routing, just before local delivery. The reply uses
    # the original Pod destination through the reverse conntrack mapping.
    return f"""
create table ip {TABLE}
add counter ip {TABLE} translated
add counter ip {TABLE} delivered
add counter ip {TABLE} rpcbind
add counter ip {TABLE} other_client
add chain ip {TABLE} callback {{ type nat hook input priority 100; policy accept; }}
add rule ip {TABLE} callback iifname "private0" ip saddr {pod} ip daddr {WAITER} tcp dport {port} ct state new counter name translated snat to {service}
add chain ip {TABLE} observe {{ type filter hook input priority 110; policy accept; }}
add rule ip {TABLE} observe ip daddr != {WAITER} return
add rule ip {TABLE} observe tcp flags & (syn | ack) != syn return
add rule ip {TABLE} observe ct original ip saddr {pod} ip saddr {service} tcp dport {port} counter name delivered
add rule ip {TABLE} observe ct original ip saddr {pod} ip saddr {pod} tcp dport 111 counter name rpcbind
add rule ip {TABLE} observe ct original ip saddr {CONTROL} ip saddr {CONTROL} tcp dport {port} counter name other_client
"""


def verify(counts):
    if counts["translated"] != 1 or any(counts[key] < 1 for key in ("delivered", "rpcbind", "other_client")):
        raise RuntimeError(f"missing scoped callback or negative control: {counts}")


def nft(*args, data=None):
    return subprocess.check_output(["nft", *args], input=data, text=True, timeout=10)


def main(action, pod, service, port):
    if os.uname().nodename != "server-b" or not Path("/sys/class/net/private0").exists():
        raise RuntimeError("expected the lab waiter VM")
    script = rules(pod, service, port)
    if action == "install":
        nft("-f", "-", data=script)
        print(f"Callback SNAT {pod} -> {service} for {WAITER}:{port}/tcp")
    elif action == "verify":
        entries = json.loads(nft("-j", "list", "table", "ip", TABLE))["nftables"]
        counts = {item["counter"]["name"]: item["counter"]["packets"]
                  for item in entries if "counter" in item}
        print("Callback SNAT counters", counts)
        verify(counts)
    elif action == "remove":
        nft("delete", "table", "ip", TABLE)
        if f"table ip {TABLE}" in nft("list", "tables").splitlines():
            raise RuntimeError("callback table still present")
        print("Removed callback SNAT table")
    else:
        raise ValueError(action)


if __name__ == "__main__":
    main(*sys.argv[1:])
