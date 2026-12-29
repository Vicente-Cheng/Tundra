"""One plan for the workflow matrix, lab records and result collector."""

import json
import os
from pathlib import Path
import sys

import mitigation
from backend import BACKENDS, CASES

REPEATED = ("kill", "planned", *mitigation.CASES)
RESULT = Path("bin/result.json")


def plan(trials):
    if trials not in ("1", "5", "10", "20"):
        raise ValueError("unsupported trial count")
    for trial in range(1, int(trials) + 1):
        for case in CASES if trial == 1 else REPEATED:
            for mode in BACKENDS:
                yield dict(trial=trial, scenario=case, backend=mode)


def identity():
    return dict(image=os.environ["TUNDRA_EXPORTER_IMAGE"], revision=os.environ["GITHUB_SHA"],
                run=os.environ["GITHUB_RUN_ID"], attempt=os.environ["GITHUB_RUN_ATTEMPT"])


def record():
    return dict(**identity(), trial=int(os.environ["STATE_TRIAL"]), scenario=os.environ["SCENARIO"],
                backend=os.environ["BACKEND"], stage="setup", verified_exports=0)


def save(row):
    RESULT.parent.mkdir(exist_ok=True)
    temp = RESULT.with_suffix(".tmp")
    temp.write_text(json.dumps(row, allow_nan=False) + "\n")
    temp.replace(RESULT)


if __name__ == "__main__":
    if sys.argv[1:] == ["matrix"]:
        print(json.dumps(list(plan(os.environ["STATE_TRIALS"]))))
    elif sys.argv[1:] == ["setup"]:
        save(record())
    else:
        raise SystemExit("expected matrix or setup")
