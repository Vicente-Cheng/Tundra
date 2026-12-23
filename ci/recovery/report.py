"""Render E38 timings from the test log, including partial runs."""

import json
import os
import sys
from pathlib import Path
from statistics import median

from transport import compare_timeouts, transport_report


def measurements(record):
    io = record["io"]
    if io["samples"] < 1:
        raise ValueError("missing verified I/O samples")
    yield "Rollout ready", record["ready"]
    yield "Grace confirmed", record["grace"]
    yield "Holder UID", record["holder"]
    for phase in ("gap", "write", "fsync", "read"):
        yield f"I/O {phase}", io[phase]
    for peer in ("csi", "direct"):
        probe = record[peer]
        yield f"{peer.upper()} total", probe["total"]
        for name in ("flock", "fcntl"):
            for phase in ("open", "read", "lock", "close"):
                yield f"{peer.upper()} {name} {phase}", probe["ops"][name][phase]


def report(lines, planned, trace=None, experiment=False, scoped=False):
    baseline = {}
    cycles = {}
    for line in lines:
        if "NLM baseline " in line:
            baseline = json.loads(line.partition("NLM baseline ")[2])
        _, marker, payload = line.partition("NLM latency ")
        if marker:
            record = json.loads(payload)
            # Ginkgo can replay earlier output in a failure report.
            cycles[record["cycle"]] = record
    print(f"\n#### Recovery timings ({len(cycles)}/{planned} cycles recorded)\n")
    if cycles:
        print("Milliseconds. Ready and grace are measured from restart. "
              "I/O values are per-cycle peaks. Peer totals include command overhead.\n")
        print("| Phase | Median | Max | Peak cycle |")
        print("| --- | ---: | ---: | ---: |")
        phases = {}
        for cycle, record in cycles.items():
            for phase, value in measurements(record):
                phases.setdefault(phase, {})[cycle] = value
        for name, values in phases.items():
            peak = max(values, key=values.get)
            print(f"| {name} | {median(values.values()):.3f} | {values[peak]:.3f} | {peak} |")
        slow = [c for c in cycles if max(v[c] for v in phases.values()) >= 30000]
        if slow:
            message = f"Timing of at least 30 s in cycle(s) {slow}. See the recovery log artifact."
            print(f"\n**{message}**")
            print(f"::warning::{message}", file=sys.stderr)
    if trace is not None and cycles:
        transport_report(baseline, cycles, trace)
    if set(cycles) != set(range(1, planned + 1)):
        raise ValueError("incomplete E38 timing series")
    if experiment:
        if planned != 20 or trace is None:
            raise ValueError("the timeout experiment requires 20 restarts and a TAP trace")
        compare_timeouts(cycles, trace, scoped)


if __name__ == "__main__":
    trace = Path(sys.argv[3]).read_text().splitlines() if len(sys.argv) > 3 else None
    report(Path(sys.argv[1]).read_text().splitlines(), int(sys.argv[2]), trace,
           experiment=os.getenv("TUNDRA_CONNTRACK_AB") == "true",
           scoped=os.getenv("TUNDRA_SCOPED") == "true")
