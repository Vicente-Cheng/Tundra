"""E63. Run the existing heartbeat sampler on B's original peer mount."""

from contextlib import contextmanager
import json
import subprocess

from fixture import require


# Keep B's heartbeat and checkpoints separate from C's and from the lock files.
SCRIPT = """
import sys
from pathlib import Path
sys.path.insert(0, "/test")
from io_probe import sample
root = Path("/data/peer-io")
root.mkdir()
control = Path("/tmp/peer-io")
control.mkdir()
(control / "trace-heartbeats").touch()
(control / "checkpoint-0").touch()
sample(root, control)
"""


def verify(baseline, report, value):
    # Use B's monotonic clock only. It does not share the runner's origin.
    stamps = report["verified_ns"]
    require(baseline["samples"] >= 1 and report["samples"] > 1
            and len(stamps) == report["samples"] + 1
            and all(a < b for a, b in zip(stamps, stamps[1:])), "invalid peer heartbeat sequence")
    gap = max(b - a for a, b in zip(stamps, stamps[1:])) / 1e6
    require(report["gap"] == gap, "incorrect peer I/O gap")
    # Sequence one precedes the first measured interval. The sampler may
    # complete more writes before it sees the stop signal.
    require(value >= 1 + baseline["samples"] + report["samples"], "holder missed the peer's last checkpoint")
    return gap


@contextmanager
def measure(t, export):
    def checkpoint(index):
        command = (f"until test -s /tmp/peer-io/heartbeat-{index}.json; do sleep 0.2; done; "
                   f"cat /tmp/peer-io/heartbeat-{index}.json")
        return json.loads(t.k("exec", "peer", "--", "timeout", "45", "sh", "-ec", command, timeout=55))

    cmd = [*export.k, "exec", "peer", "--", "timeout", "900", "python3", "-c", SCRIPT]
    with subprocess.Popen(cmd, stdout=subprocess.DEVNULL) as process:
        try:
            baseline = checkpoint(0)
            yield
            t.k("exec", "peer", "--", "touch", "/tmp/peer-io/checkpoint-1")
            report = checkpoint(1)
            t.k("exec", "peer", "--", "touch", "/tmp/peer-io/release")
            require(process.wait(timeout=30) == 0, "peer sampler failed")
        finally:
            if process.poll() is None:
                process.kill()
    value = t.k("exec", "holder", "--", "python3", "-c",
                "print(int.from_bytes(open('/data/peer-io/heartbeat','rb').read(), 'big'))")
    gap = verify(baseline, report, int(value))
    print(f"E63 server-b verified {report['samples']} samples, maximum I/O gap {gap:.1f} ms, "
          f"peak fsync {report['fsync']:.1f} ms, client-c read sequence {value}", flush=True)
