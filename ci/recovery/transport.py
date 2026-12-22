"""Correlate the remote NFS transport with exporter replacement windows."""

import re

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
