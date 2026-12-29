"""Controller takeover observations on the runner's monotonic clock."""

import math

from fixture import require


def summary(experiment, timing, decisions):
    if experiment == "E55":
        stages = ["power cut", "disk locks released", "heartbeat expired", "fence proof verified"]
    else:
        detected, = [key for key in ("A Ready=Unknown", "A Ready=False") if key in timing]
        stages = ["power cut", "fenced", detected, "out-of-service taint applied"]
    stages.extend(["old Pod gone", "RequestResets", "reset batch returned"])
    if experiment == "E53":
        stages.extend(["manager restart requested", "manager rollout complete",
                       "new Lease holder observed", "new term confirmed"])
    stages.extend(["RequestStandardStart", "AwaitStart", "attaching", "attached",
                   "gate requested", "Pod Ready", "VerifyService", "grace confirmed", "Available", "Ready"])

    def elapsed(start, end):
        delta = timing[end] - timing[start]
        require(math.isfinite(delta) and delta >= 0, f"invalid interval {start} to {end}")
        return delta

    # The client can resume before or after the Pod Ready observation.
    first = elapsed("power cut", "first verified I/O")
    startup = elapsed("gate requested", "first verified I/O")
    elapsed("first verified I/O", "Available")
    gap = timing["I/O gap across transfer"]
    require(math.isfinite(gap) and gap > 0, "invalid I/O gap")
    rows = [f"{experiment} first verified I/O {first:.1f} ms after power loss, "
            f"{startup:.1f} ms after requesting gate removal, I/O gap {gap:.1f} ms",
            "", "| Observed milestone | Since power loss (ms) | Since previous (ms) |",
            "| --- | ---: | ---: |"]
    for start, end in zip(stages, stages[1:]):
        rows.append(f"| {end} | {timing[end]:.1f} | {elapsed(start, end):.1f} |")

    rows.extend(["", "| Journal decision | Publish to observed consumption (ms) |", "| --- | ---: |"])
    for name in ("RequestResets", "RequestStandardStart", "AwaitStart", "VerifyService", "Available"):
        value = decisions[name]
        require(math.isfinite(value) and value >= 0, f"invalid decision time for {name}")
        rows.append(f"| {name} | {value:.1f} |")
    return "\n".join(rows) + "\n"
