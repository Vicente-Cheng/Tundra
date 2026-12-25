"""E45 and E46. Run in a disposable client's host network namespace."""

from ipaddress import IPv4Address, IPv4Network
import errno
import json
import os
from pathlib import Path
from uuid import UUID
import re
import socket
import struct
import subprocess

PORTS = {"nfs": (2049,), "nlm": (4045,), "both": (2049, 4045)}


def flows(rows, service, backend):
    if (IPv4Address(service) not in IPv4Network("10.43.0.0/16")
            or IPv4Address(backend) not in IPv4Network("10.42.0.0/16")):
        raise ValueError("expected the private lab Service and Pod networks")
    pattern = r"src=([\d.]+) dst=([\d.]+) sport=(\d+) dport=(\d+)"
    for row in rows.splitlines():
        if not row.startswith("tcp ") or "ESTABLISHED" not in row.split():
            continue
        pairs = re.findall(pattern, row)
        if len(pairs) != 2:
            continue
        (local, dst, sport, port), (src, reply, rport, dport) = pairs
        if dst == service and src == backend and port == rport and int(port) in PORTS["both"]:
            # Source NAT may change the reply destination and port. Pin both
            # tuples so that replacement mappings cannot inherit an old plan.
            yield [str(IPv4Address(local)), int(sport), service, int(port),
                   backend, str(IPv4Address(reply)), int(dport)]


def sockid(flow, token):
    local, sport, service, port = flow[:4]
    return (struct.pack("!HH4s12x4s12x", sport, port, socket.inet_aton(local), socket.inet_aton(service))
            + struct.pack("=III", 0, token & 0xffffffff, token >> 32))


def exchange(msg):
    with socket.socket(socket.AF_NETLINK, socket.SOCK_RAW, 4) as diag:
        diag.settimeout(5)
        diag.sendto(msg, (0, 0))
        reply, sender = diag.recvfrom(4096)
        size, kind, _, seq, _ = struct.unpack_from("=IHHII", reply)
        if sender != (0, 0) or seq != 1 or not 20 <= size <= len(reply):
            raise RuntimeError("invalid socket diagnostic response")
        return kind, reply[16:size]


def cookie(flow):
    # Read the kernel cookie directly. Some ss builds report a different
    # identifier in the sk field. Only this read may use INET_DIAG_NOCOOKIE.
    body = struct.pack("=BBBBI", socket.AF_INET, socket.IPPROTO_TCP, 0, 0, 1 << 1)
    body += sockid(flow, (1 << 64) - 1)
    kind, data = exchange(struct.pack("=IHHII", 16 + len(body), 20, 1, 1, 0) + body)
    if kind == 2:
        error, = struct.unpack_from("=i", data)
        if error == -errno.ENOENT:
            return None
        raise RuntimeError(f"socket lookup failed with errno={-error}")
    if kind != 20 or data[0] != socket.AF_INET or data[4:44] != body[8:48]:
        raise RuntimeError("unexpected socket identity")
    if data[1] != 1:  # TCP_ESTABLISHED
        return None
    lo, hi = struct.unpack_from("=II", data, 44)
    return lo | (hi << 32)


def snapshot(service, backend):
    rows = subprocess.check_output(["conntrack", "-L", "-f", "ipv4", "-p", "tcp", "-d", service], text=True)
    matches = []
    for flow in flows(rows, service, backend):
        token = cookie(flow)
        if token is not None:
            matches.append([*flow, token])
    if sorted(flow[3] for flow in matches) != [2049, 4045]:
        raise RuntimeError(f"expected one established socket per port, got {matches}")
    return sorted(matches)


def request(flow):
    # Linux inet_diag_req_v2 and inet_diag_sockid. TCP ports and addresses
    # use network order. The opaque cookie is two native-order u32 words.
    port, token = flow[3], flow[-1]
    if not 0 < token < (1 << 64) - 1 or port not in PORTS["both"]:
        raise ValueError("invalid socket cookie or port")
    body = struct.pack("=BBBBI", socket.AF_INET, socket.IPPROTO_TCP, 0, 0, 1 << 1)
    body += sockid(flow, token)
    # SOCK_DESTROY with NLM_F_REQUEST | NLM_F_ACK. No wildcard cookie.
    return struct.pack("=IHHII", 16 + len(body), 21, 5, 1, 0) + body


def destroy(flow):
    # The kernel compares the cookie during destruction. An ss -K filter
    # alone would also match a new socket that reused the four-tuple.
    kind, data = exchange(request(flow))
    error, = struct.unpack_from("=i", data)
    if kind != 2 or error:
        raise RuntimeError(f"failed SOCK_DESTROY acknowledgement, errno={-error}")
    if cookie(flow) == flow[-1]:
        raise RuntimeError("original TCP socket survived reset")


def apply(service, backend, mode, expected):
    ports = PORTS[mode]
    current = snapshot(service, backend)
    if current != expected:
        raise RuntimeError("client sockets or conntrack changed after preflight")
    reset = []
    for flow in current:
        if flow[3] in ports:
            destroy(flow)
            reset.append(flow[3])
        elif cookie(flow) != flow[-1]:
            raise RuntimeError("unselected transport changed")
    return sorted(reset)


def operate(operation):
    if "read" in operation:
        return snapshot(*operation["read"])
    if "gone" in operation:
        return all(cookie(flow) != flow[-1] for flow in operation["gone"])
    # Only the disposable B guest stores a receipt. A read never runs apply.
    if "retrieve" in operation:
        try:
            return json.loads(receipt_path(operation["retrieve"]).read_text())
        except FileNotFoundError:
            return None
    service, backend, mode, plan = operation["commit"]
    if "save" not in operation:
        return apply(service, backend, mode, plan)
    path = receipt_path(operation["save"])
    with path.open("x") as out:
        closed = apply(service, backend, mode, plan)
        json.dump({"attempt": operation["save"], "service": service, "backend": backend,
                   "plan": plan, "closed": closed}, out)
        out.flush()
        os.fsync(out.fileno())
    return closed


def receipt_path(attempt):
    return Path("/run") / f"tundra-e46-{UUID(attempt)}.json"


if __name__ == "__main__":
    import sys
    print(json.dumps(operate(json.loads(bytes.fromhex(sys.argv[1])))))
