"""Verify actual SYN_SENT lifetimes in a disposable network namespace."""

import errno
import socket
import subprocess
from pathlib import Path

import nfs_timeout

SERVICE = "192.0.2.2"
SYSCTL = Path("/proc/sys/net/netfilter/nf_conntrack_tcp_timeout_syn_sent")


def measure(host, port, expected):
    with socket.socket() as sock:
        sock.setblocking(False)
        if sock.connect_ex((host, port)) != errno.EINPROGRESS:
            raise RuntimeError("expected an unanswered connection")
        output = subprocess.check_output(
            ["conntrack", "-L", "-p", "tcp", "-d", host, "--dport", str(port),
             "--sport", str(sock.getsockname()[1])], text=True,
        )
        print(output.strip())
        row = output.split()
        if (len(output.splitlines()) != 1 or row[3] != "SYN_SENT"
                or not expected - 2 <= int(row[2]) <= expected):
            raise RuntimeError(f"expected a {expected}s SYN_SENT lifetime for {host}:{port}")


def main():
    # A private veth pair with no peer address leaves the SYNs unanswered.
    if Path("/proc/self/ns/net").samefile("/proc/1/ns/net"):
        raise RuntimeError("run in a new network namespace")
    for args in ("link add client type veth peer name sink", "link set sink up",
                 "link set client up", "address add 192.0.2.1/24 dev client"):
        subprocess.run(["ip", *args.split()], check=True)
    nfs_timeout.configure(SERVICE, True)
    try:
        print(nfs_timeout.configure(SERVICE, True))
        measure(SERVICE, 2049, 5)
        measure(SERVICE, 4045, 120)
        measure("192.0.2.3", 2049, 120)
    finally:
        nfs_timeout.configure(SERVICE, False)
    nfs_timeout.configure(SERVICE, False)
    if SYSCTL.read_text().strip() != "120":
        raise RuntimeError("unexpected namespace default")


if __name__ == "__main__":
    main()
