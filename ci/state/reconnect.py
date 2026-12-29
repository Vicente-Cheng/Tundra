"""E60. Observe the holder's original NFS transport without changing it."""

from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
import os
import re
import subprocess
import tempfile
from threading import Event
import time

import mitigation

CASES = ("delete", *mitigation.CASES)
TUPLE = re.compile(r"src=([\d.]+) dst=([\d.]+) sport=(\d+) dport=(\d+)")
SYN = re.compile(r"^(\d+\.\d+) IP ([\d.]+)\.(\d+) > ([\d.]+)\.2049: Flags \[S[EW]*\]")


def mappings(rows, service, pending=None):
    # Match the reserved port before NAT. MASQUERADE can rewrite the source
    # address and port observed on A's TAP. B uses its own Service mapping.
    result = []
    for line in rows.splitlines():
        pairs = TUPLE.findall(line)
        if not line.startswith("tcp ") or len(pairs) != 2:
            continue
        (_, dst, sport, port), (pod, client, reply, translated) = pairs
        if dst == service and port == reply == "2049" and 0 < int(sport) < 1024:
            fields = line.split()
            if pending is not None and fields[3] == "SYN_SENT":
                pending[pod] = max(pending.get(pod, 0), int(fields[2]))
            result.append([fields[3], int(sport), pod, client, int(translated)])
    return sorted(result)


def endpoints(items):
    return sorted([e["targetRef"]["uid"], ip] for item in items for e in (item.get("endpoints") or [])
                  if e["conditions"].get("ready") is True for ip in e["addresses"])


def write_stats(before, after):
    def counters(report):
        row, = [line for line in report["mountstats"] if line.startswith("WRITE:")]
        ops, transmissions, timeouts, _, _, queue, rtt, _ = map(int, row.split()[1:9])
        return [ops, transmissions, timeouts, queue, rtt]

    ops, sent, timeouts, queue, rtt = [b - a for a, b in zip(counters(before), counters(after))]
    if ops <= 0 or sent < ops or min(timeouts, queue, rtt) < 0:
        raise ValueError("invalid WRITE counter deltas")
    return dict(ops=ops, extra=sent - ops, timeouts=timeouts, queue_ms=queue, rtt_ms=rtt)


def sample(stop, read, interval, changes):
    while not stop.wait(interval):
        value = read()
        if value != changes[-1][1]:
            changes.append([time.monotonic_ns(), value])


@contextmanager
def observe(share, trace):
    if os.environ.get("RUNNER_ENVIRONMENT") != "github-hosted":
        raise RuntimeError("requires the disposable lab")

    def routes():
        items = share.get("endpointslices.discovery.k8s.io", "-l", "kubernetes.io/service-name=nlm")["items"]
        return endpoints(items)

    def flows():
        rows = subprocess.check_output(
            ["sudo", "-n", "conntrack", "-L", "-f", "ipv4", "-p", "tcp", "-d", share.address, "--dport", "2049"],
            text=True, timeout=5, stderr=subprocess.DEVNULL)
        return mappings(rows, share.address, trace["pending_s"])

    stop = Event()
    trace["service"] = share.address
    trace["pending_s"] = {}
    trace["syn_sent_s"] = int(mitigation.DEFAULT.read_text())
    # Keep only text summaries of outbound SYNs. No payload or packet file.
    cmd = ["sudo", "-n", "tcpdump", "-i", "tundra2", "-nn", "-tt", "-l", "-s", "96",
           "tcp dst port 2049 and tcp[13] & 18 = 2"]
    with tempfile.TemporaryFile(mode="w+") as out, tempfile.TemporaryFile() as err, \
            subprocess.Popen(cmd, stdout=out, stderr=err, start_new_session=True) as proc, \
            ThreadPoolExecutor(max_workers=2) as pool:
        try:
            for _ in range(100):
                if b"listening on" in os.pread(err.fileno(), 1024, 0):
                    break
                if proc.poll() is not None:
                    raise RuntimeError("cannot capture NFS SYNs")
                time.sleep(.05)
            else:
                raise TimeoutError("tcpdump startup")
            trace["offset_ns"] = time.time_ns() - time.monotonic_ns()
            tasks = []
            try:
                for key, read, interval in (("routes", routes, .4), ("flows", flows, .2)):
                    initial = read()
                    trace[key] = [[time.monotonic_ns(), initial]]
                    tasks.append(pool.submit(sample, stop, read, interval, trace[key]))
                yield
                time.sleep(1)  # Drain TAP capture and allow a final conntrack sample.
            finally:
                stop.set()
        finally:
            proc.terminate()
            proc.wait(timeout=10)
        if proc.returncode not in (0, -15) or b"\n0 packets dropped by kernel" not in os.pread(err.fileno(), 4096, 0):
            raise RuntimeError(f"incomplete NFS SYN capture: {os.pread(err.fileno(), 4096, 0)!r}")
        if abs(time.time_ns() - time.monotonic_ns() - trace["offset_ns"]) > 100_000_000:
            raise RuntimeError("runner clock changed during capture")
        for task in tasks:
            task.result()
        out.seek(0)
        trace["syn"] = packets(out, trace)


def packets(lines, trace):
    # Only attribute attempts backed by an observed reply tuple for this VIP.
    peers = {(pod, client, port) for _, flows in trace["flows"] for _, _, pod, client, port in flows}
    result = []
    for line in lines:
        match = SYN.match(line)
        if match:
            timestamp, client, port, pod = match.groups()
            if (pod, client, int(port)) in peers:
                result.append([round(float(timestamp) * 1e9) - trace["offset_ns"], pod, client, int(port)])
    return result


def analyze(trace, first_ms):
    start, old, new = trace["start_ns"], trace["old"], trace["new"]
    if old[0] == new[0] or old[1] == new[1]:
        raise ValueError("indistinguishable exporters")
    routes, flows = trace["routes"], trace["flows"]
    if not routes or not flows or not all(a[0] < b[0] for series in (routes, flows, trace["syn"])
                                          for a, b in zip(series, series[1:])):
        raise ValueError("missing or unordered transport observations")
    if not (routes[0][0] < start and routes[0][1] == [old] and routes[-1][1] == [new]):
        raise ValueError("missing EndpointSlice transition")

    def elapsed(ns):
        return (ns - start) / 1e6

    def established(entries, pod):
        return any(state == "ESTABLISHED" and ip == pod for state, _, ip, *_ in entries)

    if not (flows[0][0] < start and established(flows[0][1], old[1]) and established(flows[-1][1], new[1])):
        raise ValueError("missing conntrack transition")
    endpoint = next(elapsed(ns) for ns, ready in routes if ready == [new])
    connected = next(elapsed(ns) for ns, entries in flows if established(entries, new[1]))
    pending = [elapsed(ns) for ns, entries in flows
               if any(state == "SYN_SENT" and ip == old[1] for state, _, ip, *_ in entries)]
    peers = {(ip, client, port) for _, entries in flows for _, _, ip, client, port in entries}
    attempts = [(elapsed(ns), ip) for ns, ip, client, port in trace["syn"]
                if (ip, client, port) in peers and 0 <= elapsed(ns) <= first_ms]
    fresh = [ms for ms, ip in attempts if ip == new[1]]
    if not fresh:
        raise ValueError("no matched successor SYN before I/O")
    stale = [ms for ms, ip in attempts if ip == old[1] and ms > endpoint]
    return dict(endpoint_ms=endpoint, connected_ms=connected, new_syn_ms=min(fresh),
                old_pending_ms=min(pending, default=None), late_syn=len(stale), last_old_ms=max(stale, default=None))
