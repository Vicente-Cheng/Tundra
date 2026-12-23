#!/usr/bin/env python3
"""Opt-in, per-ClusterIP SYN_SENT timeout for locally mounted NFS on Linux."""

import argparse
import ipaddress
import subprocess

OWNER = "Tundra NFS SYN timeout v1"


def address(value):
    ip = ipaddress.IPv4Address(value)
    if ip.is_unspecified or ip.is_loopback or ip.is_multicast or ip.is_reserved:
        raise ValueError("expected a unicast IPv4 ClusterIP")
    return ip


def table(service):
    return f"tundra_nfs_{int(address(service)):08x}"


def rules(service):
    # After conntrack (-200), before Service destination NAT (-100).
    name = table(service)
    return f'''create table ip {name}
add ct timeout ip {name} reconnect {{ protocol tcp; policy = {{ syn_sent: 5 }}; }}
add chain ip {name} local_nfs {{ type filter hook output priority -150; policy accept; }}
add rule ip {name} local_nfs ip daddr {address(service)} tcp dport 2049 ct state new tcp flags & (syn | ack) == syn counter ct timeout set "reconnect" comment "{OWNER}"
'''


def nft(*args, batch=None):
    return subprocess.run(["nft", "-n", *args], input=batch, text=True,
                          stdout=subprocess.PIPE, check=True).stdout


def inspect(service):
    name = table(service)
    if f"table ip {name}" not in nft("list", "tables").splitlines():
        return None
    current = nft("list", "table", "ip", name)
    if f'comment "{OWNER}"' not in current:
        raise RuntimeError(f"refusing to manage unrelated nftables table {name}")
    return current


def configure(service, enable):
    current = inspect(service)
    if enable and current is None:
        # One exclusive, atomic batch. Never flush a shared ruleset.
        nft("-f", "-", batch=rules(service))
    elif not enable and current is not None:
        nft("delete", "table", "ip", table(service))
    current = inspect(service)
    if (current is not None) != enable:
        raise RuntimeError("unexpected nftables policy state")
    return current


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["render", "install", "show", "remove"])
    parser.add_argument("service", type=address, help="IPv4 ClusterIP of the export")
    args = parser.parse_args()
    if args.action == "render":
        print(rules(args.service), end="")
    elif args.action == "show":
        print(inspect(args.service) or "No policy installed")
    else:
        print(configure(args.service, args.action == "install") or "No policy installed")
