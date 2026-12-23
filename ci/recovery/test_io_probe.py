import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from io_probe import mount_stats, sample


class HeartbeatTest(unittest.TestCase):
    def test_only_the_heartbeat_mount_is_reported(self):
        stats = """device server:/data mounted on /data with fstype nfs statvers=1.1
            xprt: tcp 123
            WRITE: 3 4 0
device server:/other mounted on /other with fstype nfs statvers=1.1
            WRITE: 23 23 0
"""
        with patch.object(Path, "read_text", return_value=stats):
            self.assertEqual(mount_stats("/data"), ["xprt: tcp 123", "WRITE: 3 4 0"])

    def test_stall_across_checkpoint(self):
        with tempfile.TemporaryDirectory() as path:
            root = Path(path)
            markers = iter(["checkpoint-0", "checkpoint-1", "release"])

            def advance(_):
                self.assertTrue((root / "held").exists())
                (root / next(markers)).touch()

            # Simulate a 125 s fsync after the baseline checkpoint.
            ticks = [0, 1, 2, 3, 203, 204, 205, 206, 406, 407, 125407, 125408]
            with patch("io_probe.time.sleep", advance), patch(
                "io_probe.time.monotonic_ns", side_effect=[t * 10**6 for t in ticks]
            ):
                sample(root, root)
            self.assertEqual(json.loads((root / "heartbeat-0.json").read_text())["gap"], 203)
            self.assertEqual(json.loads((root / "heartbeat-1.json").read_text()), {
                "samples": 1, "write": 1, "fsync": 125000, "read": 1, "gap": 125202, "mountstats": [],
            })

    def test_opt_in_trace_includes_the_previous_checkpoint(self):
        with tempfile.TemporaryDirectory() as path:
            root = Path(path)
            for name in ("trace-heartbeats", "checkpoint-0", "checkpoint-1"):
                (root / name).touch()
            ticks = iter(range(12))

            def advance(_):
                if (root / "heartbeat-1.json").exists():
                    (root / "release").touch()

            with patch("io_probe.time.sleep", advance), patch("io_probe.time.monotonic_ns", side_effect=ticks):
                sample(root, root)
            self.assertNotIn("verified_ns", json.loads((root / "heartbeat-0.json").read_text()))
            self.assertEqual(json.loads((root / "heartbeat-1.json").read_text())["verified_ns"], [7, 11])

    def test_mismatch_never_signals_ready(self):
        with tempfile.TemporaryDirectory() as path, patch("io_probe.os.pread", return_value=b""):
            root = Path(path)
            with self.assertRaisesRegex(RuntimeError, "mismatch"):
                sample(root, root)
            self.assertFalse((root / "held").exists())


if __name__ == "__main__":
    unittest.main()
