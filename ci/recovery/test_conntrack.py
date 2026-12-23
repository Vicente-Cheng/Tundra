import io
import tempfile
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest.mock import patch

import guest
from transport import compare_timeouts


class ConntrackTest(unittest.TestCase):
    def test_disposable_guest_only(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(
            guest, "EXPERIMENT", Path(tmp) / "marker"
        ), patch.object(guest, "TIMEOUT", Path(tmp) / "value"):
            with self.assertRaises(ValueError):
                guest.set_timeout(5)
            guest.EXPERIMENT.touch()
            with self.assertRaises(ValueError):
                guest.set_timeout(1)
            self.assertFalse(guest.TIMEOUT.exists())
            self.assertEqual(guest.set_timeout(5), 5)
            self.assertEqual(guest.set_timeout(120), 120)

    def setUp(self):
        self.cycles = {}
        self.trace = []
        for cycle, timeout in enumerate((120, 5, 5, 120), 1):
            start = cycle * 200
            self.cycles[cycle] = {
                "ready": 5000,
                "route": {"old": "10.42.0.1", "new": "10.42.0.2",
                          "start_ms": start * 1000, "end_ms": (start + 150) * 1000,
                          "control": {"syn_sent_s": timeout}},
                "io": {"fsync": timeout * 1000, "gap": timeout * 1000 + 200},
            }
            for offset, pod in ((1, 1), (timeout - 1, 1), (timeout + 2, 2)):
                self.trace.append(
                    f"{start + offset}.000000 IP 192.168.241.2.820 > 10.42.0.{pod}.2049: Flags [S], seq 1"
                )

    def test_counts_cycles_instead_of_packets(self):
        with redirect_stdout(io.StringIO()) as summary:
            compare_timeouts(self.cycles, self.trace)
        self.assertIn("| 120s | 2 | 2 | 2 | 122000 | 120000.0 | 120000.0 | 2 |", summary.getvalue())
        self.assertIn("| 5s | 2 | 2 | 0 | 7000 | 5000.0 | 5000.0 | 0 |", summary.getvalue())

    def test_clean_restarts_are_inconclusive(self):
        trace = [line for line in self.trace if "10.42.0.2" in line]
        with redirect_stdout(io.StringIO()) as summary:
            compare_timeouts(self.cycles, trace)
        self.assertIn("Inconclusive", summary.getvalue())

    def test_missing_evidence(self):
        with self.assertRaisesRegex(ValueError, "missing replacement"):
            compare_timeouts(self.cycles, self.trace[:-1])
        self.cycles[2]["route"]["control"]["syn_sent_s"] = 120
        with self.assertRaisesRegex(ValueError, "unexpected guest timeout"):
            compare_timeouts(self.cycles, self.trace)
