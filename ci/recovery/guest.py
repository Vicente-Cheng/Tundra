"""Compare a new TCP flow with the existing NFS transport on the E38 guest."""

import json
import socket
import subprocess
import sys
import time
from pathlib import Path

TIMEOUT = Path("/proc/sys/net/netfilter/nf_conntrack_tcp_timeout_syn_sent")
EXPERIMENT = Path("/run/tundra-conntrack-experiment")


def set_timeout(seconds):
    if not EXPERIMENT.is_file() or seconds not in (120, 5):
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
    if sys.argv[1] == "timeout":
        print(set_timeout(int(sys.argv[2])))
    else:
        print(json.dumps(check(sys.argv[1])))
