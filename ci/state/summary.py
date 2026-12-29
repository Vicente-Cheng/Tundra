"""Pair E58 evidence only within one image, merge revision and workflow attempt."""

import json
import math
import os
from pathlib import Path

from backend import BACKENDS, CASES


def validate(row, case, mode):
    for key, expected in (("backend", mode), ("scenario", case), ("image", os.environ["TUNDRA_EXPORTER_IMAGE"]),
                          ("revision", os.environ["GITHUB_SHA"]), ("attempt", os.environ["GITHUB_RUN_ATTEMPT"])):
        if row[key] != expected:
            raise ValueError("foreign trial")
    if row["stage"] != "complete":
        raise ValueError("incomplete")
    if case == "partition":
        if row["drops"] <= 0 or row["frozen"] != int(mode == "secret"):
            raise ValueError("missing partition evidence")
        metrics = ["peak_ms"]
    else:
        if case == "power" and row["rejoined"] is not True:
            raise ValueError("missing guest return")
        expected = "held" if case in ("power", "kill") else "given back"
        if mode == "secret" and row["predecessor"] != expected:
            raise ValueError("wrong Secret handoff")
        metrics = ["ready_ms", "first_ms", "gap_ms", "grace_ms"]
    if not all(math.isfinite(row[k]) and row[k] > 0 for k in metrics):
        raise ValueError("invalid measurement")


def main():
    lines = ["## E58 · ArcticWolf state backend comparison", "", os.environ["TUNDRA_EXPORTER_IMAGE"], "",
             "One independent run per cell. All times are seconds. A dash means not applicable or unverified.",
             "", "| Scenario | State | Result | Pod ready | First I/O | Gap | Grace | Frozen during partition |",
             "| --- | --- | --- | ---: | ---: | ---: | ---: | --- |"]
    failed = False
    for case in CASES:
        for mode in BACKENDS:
            artifact = f"state-{os.environ['GITHUB_RUN_ATTEMPT']}-{case}-{mode}"
            try:
                row = json.loads((Path("results") / artifact / "result.json").read_text())
                validate(row, case, mode)
            except (OSError, ValueError, TypeError, KeyError) as err:
                print(case, mode, err)
                failed = True
                lines.append(f"| {case} | {mode} | incomplete | - | - | - | - | - |")
                continue
            times = [f"{row[k] / 1000:.2f}" if k in row else "-"
                     for k in ("ready_ms", "first_ms", "gap_ms", "grace_ms")]
            frozen = str(bool(row["frozen"])) if case == "partition" else "-"
            lines.append(f"| {case} | {mode} | passed | " + " | ".join(times) + f" | {frozen} |")
    output = "\n".join(lines)
    print(output)
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as summary:
        print(output, file=summary)
    if failed:
        raise SystemExit("E58 has missing or invalid results")


if __name__ == "__main__":
    main()
