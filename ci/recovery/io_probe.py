"""Sample a separate file on the remote CSI mount while the holder owns both locks."""

import json
import os
import time
from pathlib import Path


def mount_stats(root):
    # Keep raw cumulative RPC counts and transport state for this mount only.
    rows = []
    selected = False
    for line in Path("/proc/self/mountstats").read_text().splitlines():
        if line.startswith("device "):
            selected = f" mounted on {root} with fstype nfs " in line
        elif selected and line.strip().startswith(("xprt:", "READ:", "WRITE:", "COMMIT:")):
            rows.append(line.strip())
    return rows


def sample(root, control=Path("/tmp")):
    previous = None
    cycle = 0
    count = 0
    peaks = {}
    sequence = 0
    verified = None
    with (root / "heartbeat").open("xb+", buffering=0) as file:
        while not (control / "release").exists():
            # Only acknowledge a checkpoint after a fresh, verified transaction.
            checkpoint = (control / f"checkpoint-{cycle}").exists()
            sequence += 1
            data = sequence.to_bytes(8, "big")
            start = time.monotonic_ns()
            if os.pwrite(file.fileno(), data, 0) != len(data):
                raise RuntimeError("short heartbeat write")
            written = time.monotonic_ns()
            os.fsync(file.fileno())
            synced = time.monotonic_ns()
            if os.pread(file.fileno(), len(data), 0) != data:
                raise RuntimeError("heartbeat data mismatch")
            done = time.monotonic_ns()
            if verified is not None:
                verified.append(done)
            if previous is None:
                (control / "held").touch()
            else:
                count += 1
                for name, elapsed in (("write", written - start), ("fsync", synced - written),
                                      ("read", done - synced), ("gap", done - previous)):
                    peaks[name] = max(peaks.get(name, 0), elapsed / 1e6)
                if checkpoint:
                    report = {"samples": count, **peaks, "mountstats": mount_stats(root)}
                    if verified is not None:
                        report["verified_ns"] = verified
                    # E40 shares the runner clock. Include the checkpoint itself
                    # so the next window cannot lose a gap at its boundary.
                    verified = [done] if (control / "trace-heartbeats").exists() else None
                    report = json.dumps(report)
                    print(f"Heartbeat {cycle}: {report}", flush=True)
                    tmp = control / "heartbeat.tmp"
                    tmp.write_text(report)
                    tmp.replace(control / f"heartbeat-{cycle}.json")
                    cycle += 1
                    count = 0
                    peaks.clear()
            # Carry this timestamp across checkpoints so stalls cannot fall
            # between measurement windows.
            previous = done
            time.sleep(0.2)
