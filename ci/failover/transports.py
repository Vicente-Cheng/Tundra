"""Inspect the lab client's NFS transports before B receives either disk."""

from ipaddress import IPv4Address
import re
import subprocess
import sys


def stale_flows(rows, service, old):
    # Match the Service in the original tuple and the fenced backend in
    # the reply tuple. Ignore other ports, backends and unestablished flows.
    pattern = r"src=([\d.]+) dst=([\d.]+) sport=(\d+) dport=(\d+)"
    for line in rows.splitlines():
        if not line.startswith("tcp ") or "ESTABLISHED" not in line.split():
            continue
        tuples = re.findall(pattern, line)
        if len(tuples) != 2:
            continue
        (local, dest, sport, port), (backend, _, reply_port, _) = tuples
        if dest == service and backend == old and port == reply_port and port in ("2049", "4045"):
            yield str(IPv4Address(local)), sport, port


def inspect(service, old, reset):
    rows = subprocess.check_output(["conntrack", "-L", "-f", "ipv4", "-p", "tcp", "-d", service], text=True)
    closed = 0
    for local, sport, port in stale_flows(rows, service, old):
        match = ["state", "established", "src", local, "sport", "=", ":" + sport,
                 "dst", service, "dport", "=", ":" + port]
        current = subprocess.check_output(["ss", "-Hnto", *match], text=True).strip()
        if not current:
            continue
        print(f"Fenced backend {old} on TCP {port}: {current}", flush=True)
        if reset:
            # Only target an established socket with this exact four-tuple.
            result = subprocess.check_output(["ss", "-HKnt", *match], text=True)
            if not result.strip():
                raise RuntimeError("no matching socket reset confirmed by ss")
            print(f"Reset {local}:{sport} -> {service}:{port}", flush=True)
            closed += 1
    if reset and not closed:
        raise RuntimeError("no stale transport to exercise on this client")


if __name__ == "__main__":
    _, service, old, mode = sys.argv
    inspect(str(IPv4Address(service)), str(IPv4Address(old)), mode == "reset")
