"""Compare a new TCP flow with the existing NFS transport on the E38 guest."""

import json
import re
import socket
import subprocess
import sys
import time
from pathlib import Path

TIMEOUT = Path("/proc/sys/net/netfilter/nf_conntrack_tcp_timeout_syn_sent")
EXPERIMENT = Path("/run/tundra-conntrack-experiment")
SCOPED = Path("/run/tundra-scoped")
if SCOPED.is_dir():
    sys.path.insert(0, str(SCOPED))
    import nfs_timeout


def packets(current):
    if current is None:
        return -1
    match = re.search(r"counter packets (\d+)", current)
    if not match:
        raise RuntimeError("missing scoped NFS counter")
    return int(match[1])


def set_policy(service, seconds):
    if not SCOPED.is_dir() or not EXPERIMENT.is_file() or seconds not in (120, 5):
        raise ValueError("expected the scoped experiment guest and a known timeout")
    current = nfs_timeout.configure(service, seconds == 5)
    if int(TIMEOUT.read_text()) != 120:
        raise RuntimeError("the guest-wide timeout changed")
    return packets(current)


def set_timeout(seconds):
    if SCOPED.is_dir() or not EXPERIMENT.is_file() or seconds not in (120, 5):
        raise ValueError("expected the disposable experiment guest and a known timeout")
    TIMEOUT.write_text(f"{seconds}\n")
    actual = int(TIMEOUT.read_text())
    if actual != seconds:
        raise RuntimeError("unexpected SYN_SENT timeout")
    return actual


def check(service):
    # Snapshot the original sockets before adding the control connection.
    sockets = subprocess.check_output(
        ["ss", "-Hnto", "dst", service, "and", "dport", "=", ":2049"], text=True
    ).splitlines()
    result = {"sockets": sockets}
    if EXPERIMENT.is_file():
        result["syn_sent_s"] = int(TIMEOUT.read_text())
    if SCOPED.is_dir():
        # Read before the fresh TCP probe so it cannot satisfy the match check.
        result["nft_packets"] = packets(nfs_timeout.inspect(service))
    with socket.socket() as probe:
        probe.settimeout(2)
        start = time.monotonic_ns()
        try:
            probe.connect((service, 2049))
            result["status"] = "connected"
        except OSError as error:
            result["status"] = type(error).__name__
        result["ms"] = (time.monotonic_ns() - start) / 1e6
        result["port"] = probe.getsockname()[1]
        # The reply tuple identifies the DNAT destination of each flow.
        result["flows"] = subprocess.check_output(
            ["conntrack", "-L", "-p", "tcp", "-d", service, "--dport", "2049"],
            text=True, stderr=subprocess.DEVNULL,
        ).splitlines()
    return result


if __name__ == "__main__":
    if sys.argv[1] == "policy":
        print(set_policy(sys.argv[2], int(sys.argv[3])))
    elif sys.argv[1] == "timeout":
        print(set_timeout(int(sys.argv[2])))
    else:
        print(json.dumps(check(sys.argv[1])))
