"""E56. Collect independent E55 results without parsing human-readable logs."""

import json
import math
import os
from pathlib import Path
import sys

TRIAL = Path("bin/fast-trial.json")
STAGES = ("setup", "preflight", "partition", "takeover", "lock checks", "cleanup", "complete")
EXPECTED_GRACE = {"Notified": 2, "Recorded": 2, "Granted": 2, "Refused": 0}
METRICS = ("API partition detected", "heartbeat expired", "fence proof verified", "first verified I/O",
           "I/O gap across transfer", "maximum I/O gap", "grace confirmed", "Ready")


def identity():
    return {key: os.environ[key] for key in ("GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT", "GITHUB_SHA",
                                             "TUNDRA_EXPORTER_IMAGE")}


def record(stage, **fields):
    """Persist the current phase even if the next check fails or times out."""
    trial = os.environ.get("TUNDRA_TRIAL")
    if not trial:
        return
    if stage == "setup":
        TRIAL.parent.mkdir(exist_ok=True)
        data = dict(identity(), trial=int(trial))
    else:
        data = json.loads(TRIAL.read_text())
        if STAGES.index(stage) != STAGES.index(data["stage"]) + 1:
            raise RuntimeError("out-of-order E55 evidence")
    data.update(fields, stage=stage)
    tmp = TRIAL.with_suffix(".tmp")
    tmp.write_text(json.dumps(data, allow_nan=False, indent=2) + "\n")
    tmp.replace(TRIAL)


def validate(data, expected, trial):
    if any(data[key] != value for key, value in expected.items()) or data["trial"] != trial:
        raise ValueError("foreign trial")
    stage = STAGES.index(data["stage"])
    if stage >= STAGES.index("takeover"):
        if data["same_writer"] is not True:
            raise ValueError("partition caused a transfer")
    if stage >= STAGES.index("lock checks"):
        if data["grace"] != EXPECTED_GRACE:
            raise ValueError("unexpected grace")
        times = data["ms"]
        for name in METRICS:
            value = times[name]
            if type(value) not in (int, float) or not math.isfinite(value) or value <= 0:
                raise ValueError("invalid timing")
        for end in ("first verified I/O", "grace confirmed"):
            if not times["heartbeat expired"] <= times["fence proof verified"] <= times[end] <= times["Ready"]:
                raise ValueError("out-of-order milestones")
        if times["maximum I/O gap"] < times["I/O gap across transfer"]:
            raise ValueError("invalid I/O gap")
    if stage >= STAGES.index("cleanup"):
        if data["retained_until_release"] is not True or data["callback_verified"] is not True:
            raise ValueError("missing lock evidence")
    return stage


def report(directory, trials, expected):
    if not trials or trials != list(range(1, len(trials) + 1)):
        raise ValueError("expected a nonempty sequence of unique trial IDs")
    completed, partitions, locks = [], 0, 0
    rows = ["| Trial | Last phase | Partition (ms) | Expiry (ms) | First I/O (ms) | Gap (ms) |",
            "| ---: | --- | ---: | ---: | ---: | ---: |"]
    for trial in trials:
        path = directory / f"fast-{expected['GITHUB_RUN_ATTEMPT']}-{trial}" / TRIAL.name
        try:
            data = json.loads(path.read_text())
            stage = validate(data, expected, trial)
        except FileNotFoundError:
            phase = "missing"
        except (ValueError, KeyError, TypeError, OverflowError):
            phase = "invalid"
        else:
            partitions += stage >= STAGES.index("takeover")
            locks += stage >= STAGES.index("cleanup")
            phase = STAGES[stage]
            if phase == "complete":
                times = data["ms"]
                completed.append(times)
                rows.append(f"| {trial} | complete | {times['API partition detected']:.1f} | "
                            f"{times['heartbeat expired']:.1f} | {times['first verified I/O']:.1f} | "
                            f"{times['I/O gap across transfer']:.1f} |")
                continue
        rows.append(f"| {trial} | {phase} | — | — | — | — |")

    n, total = len(completed), len(trials)
    lines = ["## E56 fast detection stability", "",
             f"Attempt {expected['GITHUB_RUN_ATTEMPT']} · Tundra `{expected['GITHUB_SHA']}`",
             f"ArcticWolf `{expected['TUNDRA_EXPORTER_IMAGE']}`", "",
             f"**{n}/{total} complete** · Same writer after partition {partitions}/{total} · "
             f"Verified lock recovery {locks}/{total} ({locks / total:.1%} of planned trials)", "",
             "An unfinished phase leaves subsequent checks unverified. Only complete trials enter percentiles.",
             "", *rows]
    if n:
        lines.extend(["", f"Nearest-rank observations in milliseconds (n = {n}).",
                      "With fewer than 20 samples P95 equals the maximum." if n < 20 else "",
                      "", "| Observation | P50 | P95 | Max |", "| --- | ---: | ---: | ---: |"])
        for metric in METRICS:
            values = sorted(item[metric] for item in completed)
            median, p95 = (values[math.ceil(q * n) - 1] for q in (0.50, 0.95))
            lines.append(f"| {metric} | {median:.1f} | {p95:.1f} | {values[-1]:.1f} |")
    return "\n".join(lines), n == total


if __name__ == "__main__":
    if sys.argv[1:] == ["setup"]:
        record("setup")
    else:
        text, passed = report(Path("results"), json.loads(os.environ["TRIALS"]), identity())
        print(text)
        with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as output:
            print(text, file=output)
        if not passed or os.environ["LAB_RESULT"] != "success":
            sys.exit("Incomplete fast detection matrix or failed lab job")
