"""Compare backend and policy latency across verified pairs within one attempt."""

import json
import math
import os
from pathlib import Path

import mitigation
import reconnect
from backend import BACKENDS, CASES
from trials import identity, plan

GRACE = "2 of 2 recorded client(s) told, 2 reclaim(s) granted, 0 refused"
METRICS = ("ready_ms", "first_ms", "gap_ms", "grace_ms")


class Incomplete(ValueError):
    """The lab stopped before completing its evidence checks."""


def validate(row, cell):
    for key, expected in {**identity(), **cell}.items():
        if type(row[key]) is not type(expected) or row[key] != expected:
            raise ValueError("foreign trial")
    case, mode = cell["scenario"], cell["backend"]
    if row["stage"] != "complete":
        raise Incomplete(row["stage"])
    if type(row["verified_exports"]) is not int or row["verified_exports"] != (2 if case in mitigation.CASES else 1):
        raise ValueError("missing lock checks")
    if case == "partition":
        if row["drops"] <= 0 or row["frozen"] != int(mode == "secret"):
            raise ValueError("missing partition evidence")
        metrics = ("peak_ms",)
    else:
        if case == "power" and row["rejoined"] is not True:
            raise ValueError("missing guest return")
        expected = "held" if case in ("power", "kill") else "given back"
        if mode == "secret" and row["predecessor"] != expected:
            raise ValueError("wrong Secret handoff")
        if row["grace_verified"] is not True or row["grace"] != [GRACE]:
            raise ValueError("invalid reclaim evidence")
        metrics = METRICS
    if not all(type(row[k]) in (float, int) and math.isfinite(row[k]) and row[k] > 0 for k in metrics):
        raise ValueError("invalid measurement")
    if case in reconnect.CASES:
        trace = row["transport"]
        if case in mitigation.CASES:
            mitigation.verify(case, trace)
        row["timing"] = reconnect.analyze(trace, row["first_ms"])


def artifact(cell):
    return f"state-{os.environ['GITHUB_RUN_ATTEMPT']}-{cell['trial']}-{cell['scenario']}-{cell['backend']}"


def distribution(values):
    if not values:
        return "-"
    ordered = sorted(values)
    return " / ".join(f"{ordered[math.ceil(len(ordered) * p / 100) - 1] / 1000:.2f}" for p in (50, 95, 100))


def transport(rows):
    yield "### E60 · Holder reconnects"
    yield ""
    yield "Seconds from deletion. Late SYNs target the old Pod after observing the ready successor EndpointSlice."
    yield "WRITE columns are cumulative checkpoint deltas. Control gap covers the untouched Service."
    yield ""
    yield ("| Trial | Case | State | Endpoint | Old SYN_SENT | Late SYNs | Last late | New SYN | "
           "Established | I/O | Peak fsync | WRITE extra / timeouts | Queue / RTT | Control gap |")
    yield "| --- | --- | --- |" + " ---: |" * 11

    def seconds(ms):
        return "-" if ms is None else f"{ms / 1000:.2f}"

    for (case, trial, mode), row in rows.items():
        if case not in reconnect.CASES:
            continue
        trace, timing = row["transport"], row["timing"]
        write = trace["write"]
        yield (f"| {trial} | {case} | {mode} | {seconds(timing['endpoint_ms'])} | "
               f"{seconds(timing['old_pending_ms'])} | {timing['late_syn']} | {seconds(timing['last_old_ms'])} | "
               f"{seconds(timing['new_syn_ms'])} | {seconds(timing['connected_ms'])} | {seconds(row['first_ms'])} | "
               f"{seconds(trace['fsync_ms'])} | {write['extra']} / {write['timeouts']} | "
               f"{seconds(write['queue_ms'])} / {seconds(write['rtt_ms'])} | {seconds(trace.get('control_gap_ms'))} |")


def comparison(valid, trials):
    yield "### E61 · Multi-Service SYN_SENT policy"
    yield ""
    yield "Only matched baseline and scoped trials for the same backend contribute. Times are seconds."
    yield "Pending counts trials with an old-Pod SYN_SENT sample. TTL is its largest observed remaining lifetime."
    yield "Late counts trials with a matched old-Pod SYN after the new endpoint was observed."
    yield ""
    yield ("| State | Policy | Pairs | Pending | Max TTL | Late | I/O ≥30 s | First I/O p50 / p95 / max | "
           "Peak fsync p50 / p95 / max | Max control gap |")
    yield "| --- | --- | ---: | ---: | ---: | ---: | ---: | --- | --- | ---: |"
    notes = []
    for mode in BACKENDS:
        paired = [i for i in range(1, int(trials) + 1)
                  if all((case, i, mode) in valid for case in mitigation.CASES)]
        for case in mitigation.CASES:
            rows = [valid[case, i, mode] for i in paired]
            traces = [r["transport"] for r in rows]
            ttl = [t["pending_s"][t["old"][1]] for t in traces if t["old"][1] in t["pending_s"]]
            late = sum(r["timing"]["late_syn"] > 0 for r in rows)
            slow = sum(r["first_ms"] >= 30000 for r in rows)
            first = distribution([r["first_ms"] for r in rows])
            sync = distribution([t["fsync_ms"] for t in traces])
            gap = f"{max(t['control_gap_ms'] for t in traces) / 1000:.2f}" if traces else "-"
            label = "120 s default" if case == "multi" else "5 s scoped"
            yield (f"| {mode} | {label} | {len(rows)}/{trials} | {len(ttl)} | {max(ttl, default='-')} | "
                   f"{late} | {slow} | {first} | {sync} | {gap} |")
            if case == "multi" and not any(r["timing"]["late_syn"] and r["first_ms"] >= 30000 for r in rows):
                notes.append(f"{mode}: no baseline stall with a late SYN")
            if case == "multi-scoped" and not ttl:
                notes.append(f"{mode}: no scoped old-Pod SYN_SENT sample")
    for note in notes:
        yield ""
        yield f"Inconclusive for mitigation ({note})."


def report(root, trials):
    cells = list(plan(trials))
    expected = {artifact(cell) for cell in cells}
    extra = {path.name for path in root.iterdir()} - expected if root.exists() else set()
    if extra:
        print("Unexpected artifacts", sorted(extra))
    valid = {}
    details = ["| Trial | Scenario | State | Result | Pod ready | First I/O | Gap | Grace | Frozen |",
               "| ---: | --- | --- | --- | ---: | ---: | ---: | ---: | --- |"]
    for cell in cells:
        name = artifact(cell)
        case, mode, trial = cell["scenario"], cell["backend"], cell["trial"]
        prefix = f"| {trial} | {case} | {mode} |"
        try:
            row = json.loads((root / name / "result.json").read_text())
            validate(row, cell)
        except (OSError, ValueError, TypeError, KeyError, OverflowError, IndexError, AttributeError) as err:
            print(name, err)
            reason = "missing" if isinstance(err, FileNotFoundError) else "invalid"
            if isinstance(err, Incomplete) and str(err) in (
                    "setup", "initial locks", "partition", "replacement", "grace observation",
                    "I/O verification", "grace verification", "transport verification", "source return", "lock verification"):
                reason = "failed at " + str(err)
            details.append(f"{prefix} {reason} | - | - | - | - | - |")
            continue
        valid[case, trial, mode] = row
        times = [f"{row[k] / 1000:.2f}" if case != "partition" else "-" for k in METRICS]
        frozen = str(bool(row["frozen"])) if case == "partition" else "-"
        details.append(f"{prefix} passed | " + " | ".join(times) + f" | {frozen} |")

    lines = ["## ArcticWolf state backend stability", "", identity()["image"], "",
             f"Verified {len(valid)}/{len(cells)} trials, {len(extra)} unexpected artifacts.",
             "Times in seconds from complete pairs only (nearest-rank p50 / p95 / max).",
             "With fewer than 20 pairs p95 is the maximum. A dash means unavailable.", "",
             "| Scenario | State | Verified | Pairs | Pod ready | First I/O | Gap | Grace |",
             "| --- | --- | ---: | ---: | --- | --- | --- | --- |"]
    for case in CASES:
        planned = [c["trial"] for c in cells if c["scenario"] == case and c["backend"] == "pvc"]
        paired = [i for i in planned if all((case, i, mode) in valid for mode in BACKENDS)]
        for mode in BACKENDS:
            count = sum((case, i, mode) in valid for i in planned)
            rows = [valid[case, i, mode] for i in paired] if case != "partition" else []
            stats = [distribution([r[k] for r in rows]) for k in METRICS]
            lines.append(f"| {case} | {mode} | {count}/{len(planned)} | {len(paired)} | " + " | ".join(stats) + " |")
    lines.extend(["", *comparison(valid, trials), "", *transport(valid)])
    return "\n".join(lines + ["", "### Individual trials", ""] + details), len(valid) == len(cells) and not extra


if __name__ == "__main__":
    output, passed = report(Path("results"), os.environ["STATE_TRIALS"])
    print(output)
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as summary:
        print(output, file=summary)
    if not passed:
        raise SystemExit("Missing, invalid or unexpected state backend trials")
