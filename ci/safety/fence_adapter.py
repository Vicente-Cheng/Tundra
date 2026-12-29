#!/usr/bin/env python3
"""Disposable infrastructure adapter for the external Standard HA fencing host."""

import json
import os
from pathlib import Path
import sys

from fixture import require, wait
import qemu
import standard


def execute(action, request):
    require(request["Protocol"] == "tundra.fencing/v1" and request["Action"] == action, "invalid request")
    journal = json.loads((Path(os.environ["TUNDRA_LAB"]) / "e51/journal.json").read_text())
    enrollment = request["Enrollment"]
    require(all(enrollment[name] == journal[name] for name in ("RunID", "JournalUID", "PlanDigest", "SpecDigest")),
            "enrollment changed")
    op = enrollment["Fence"]["Operation"]
    require(op == journal["Fence"]["Operation"] and request["Epoch"] == op["PreviousEpoch"] + (action != "owner"),
            "unexpected owner")
    results = {"owner": "enrolled", "cut": "detached", "detached": "detached", "receipts": "verified",
               "reset": "reset", "attached": "running", "start": "running"}
    result = results[action]
    # Only attest after the existing QEMU checks have verified both actual
    # image locks, pinned instance identity and action-specific conditions.
    supervised = os.environ.get("TUNDRA_SUPERVISED") == "true"
    directory = Path(os.environ["TUNDRA_LAB"]) / "e51"
    parent = os.getppid()
    if supervised and action in ("cut", "reset", "start"):
        with (directory / "effects").open("a") as out:
            print(action, file=out)
    standard.hardware(action, op)
    if supervised and action == "reset":
        # Simulate a lost reply after both kernels have committed the batch.
        (directory / "reset-waiting").touch(exist_ok=False)
        wait(lambda: os.getppid() != parent, timeout=30, interval=0.1)
        sys.exit(1)
    isolated = action != "owner"
    print(f"External adapter verified {action} epoch {request['Epoch']}", file=sys.stderr)
    return dict(Protocol=request["Protocol"], Action=action, Challenge=request["Challenge"], Epoch=request["Epoch"],
                SourceInstance=op["Source"]["InstanceID"], DataID=op["Data"]["VolumeID"], StateID=op["State"]["VolumeID"],
                Result=result, RunID=journal["RunID"] if result == "running" else "",
                SourceIsolated=isolated, DataExclusive=isolated, StateExclusive=isolated)


if __name__ == "__main__":
    require(os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted" and os.environ.get("SCENARIO") == "controller",
            "disposable controller lab required")
    sys.path.insert(0, "ci/granted")
    sys.path.insert(0, "lab28/ci/failover")
    # Keep subprocess diagnostics off the single JSON response channel.
    with os.fdopen(os.dup(1), "w") as output:
        os.dup2(2, 1)
        try:
            json.dump(execute(sys.argv[1], json.load(sys.stdin)), output)
        except qemu.UnsupportedImage as err:
            print(err, file=sys.stderr)
            sys.exit(42)
