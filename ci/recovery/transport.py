"""Correlate the remote NFS transport with exporter replacement windows."""

import re
from statistics import median

SYN = re.compile(r"^(\d+\.\d+) IP 192\.168\.241\.2\.(\d+) > ([\d.]+)\.2049: Flags \[S[EW]*\]")


def write_delta(previous, current):
    def counters(sample):
        for line in sample.get("mountstats", []):
            fields = line.split()
            if fields[:1] == ["WRITE:"] and len(fields) >= 9:
                return [int(n) for n in fields[1:9]]

    before, after = counters(previous), counters(current)
    if not before or not after or any(a < b for a, b in zip(after, before)):
        return "n/a"
    # Linux RPC iostats count queue and round-trip milliseconds cumulatively.
    return f"{after[5] - before[5]} / {after[6] - before[6]}"


def syn_times(lines):
    for line in lines:
        match = SYN.match(line)
        if match:
            timestamp, port, dest = match.groups()
            yield int(float(timestamp) * 1000), int(port), dest


def reconnects(record, packets):
    route = record["route"]
    if route["old"] == route["new"] or not packets:
        return "n/a", "n/a"
    start = route["start_ms"]
    old = 0
    first = None
    for timestamp, port, dest in packets:
        # CSI uses a reserved source port. Exclude ephemeral control connections.
        if port >= 1024 or not start <= timestamp <= route["end_ms"]:
            continue
        elapsed = timestamp - start
        if dest == route["old"] and elapsed >= record["ready"]:
            old += 1
        if dest == route["new"] and first is None:
            first = elapsed
    return old, first if first is not None else "unseen"


def transport_report(baseline, cycles, trace):
    packets = list(syn_times(trace))
    print("\n#### Remote CSI reconnects\n")
    print("Times in ms. WRITE totals are counter deltas. SYNs include retries. "
          "The fresh TCP check runs after grace from the holder VM.\n")
    print("| Cycle | Peak fsync | WRITE queue / RTT | Old SYNs after ready | First new SYN | Fresh TCP |")
    print("| --- | ---: | ---: | ---: | ---: | ---: |")
    for cycle, record in sorted(cycles.items()):
        previous = baseline if cycle == 1 else cycles.get(cycle - 1, {}).get("io", {})
        delta = write_delta(previous, record["io"])
        old, first = reconnects(record, packets)
        control = record["route"]["control"]
        fresh = f"{control['ms']:.2f}" if control["status"] == "connected" else control["status"]
        print(f"| {cycle} | {record['io']['fsync']:.1f} | {delta} | {old} | {first} | {fresh} |")
    if not any(port < 1024 for _, port, _ in packets):
        raise ValueError("no reserved-port NFS SYNs in the E38 TAP trace")


def scoped_timeout(route):
    if route["control"].get("syn_sent_s") != 120:
        raise ValueError("expected the guest-wide SYN_SENT timeout to stay at 120s")
    before = route.get("nft_before")
    after = route["control"].get("nft_packets")
    if before == after == -1:
        return 120
    if isinstance(before, int) and isinstance(after, int) and 0 <= before < after:
        return 5
    raise ValueError("missing policy evidence or no new NFS match before the control probe")


def compare_timeouts(cycles, trace, scoped=False):
    """Verify the guest readbacks and distinguish old-backend attempts from clean reconnects."""
    packets = list(syn_times(trace))
    groups = {120: [], 5: []}
    for cycle, record in sorted(cycles.items()):
        route = record["route"]
        seconds = scoped_timeout(route) if scoped else route["control"].get("syn_sent_s")
        if seconds != (120, 5, 5, 120)[(cycle - 1) % 4]:
            raise ValueError(f"unexpected guest timeout in cycle {cycle}: {seconds}")
        old_after, first = reconnects(record, packets)
        if not isinstance(first, int):
            raise ValueError(f"missing replacement SYN or distinct Pod IP in cycle {cycle}")
        old = any(port < 1024 and dest == route["old"] and route["start_ms"] <= ts <= route["end_ms"]
                  for ts, port, dest in packets)
        groups[seconds].append((record["io"], old, old_after > 0, first))

    print("\n#### Paired RC2 conntrack experiment\n")
    if scoped:
        print("Only the NFS ClusterIP on TCP 2049 used the short policy. The guest default stayed at 120 s.\n")
    print("Times in ms. Old Pod columns count cycles with at least one reserved-port SYN.\n")
    print("| SYN_SENT | Cycles | Old Pod | Old after ready | First new SYN max | "
          "fsync median | fsync max | fsync ≥30 s | Gap max |")
    print("| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |")
    for seconds, rows in groups.items():
        io, old, late, first = zip(*rows)
        sync = [sample["fsync"] for sample in io]
        gap = max(sample["gap"] for sample in io)
        print(f"| {seconds}s | {len(rows)} | {sum(old)} | {sum(late)} | {max(first)} | "
              f"{median(sync):.1f} | {max(sync):.1f} | {sum(ms >= 30000 for ms in sync)} | {gap:.1f} |")
    if not any(row[2] and row[0]["fsync"] >= 30000 for row in groups[120]):
        print("\nInconclusive. The baseline did not reproduce a slow fsync with late old-Pod SYNs.")
    elif not any(row[1] for row in groups[5]):
        print("\nInconclusive. No old-Pod SYNs were observed with the shorter timeout.")
