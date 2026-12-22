import io
import json
import unittest
from contextlib import redirect_stderr, redirect_stdout

from report import report


def line(cycle, total):
    ops = dict.fromkeys(("open", "read", "lock", "close"), 0.125)
    peer = {"total": 40, "ops": {"flock": ops, "fcntl": ops}}
    return "  NLM latency " + json.dumps({
        "cycle": cycle, "ready": 5000, "grace": 9500, "holder": 50,
        "io": {"samples": 42, "gap": 6200, "write": 1, "fsync": 6000, "read": 1},
        "csi": {**peer, "total": total}, "direct": peer,
    })


class ReportTest(unittest.TestCase):
    def test_slow_exec_is_distinct_from_lock_latency(self):
        with redirect_stdout(io.StringIO()) as summary, redirect_stderr(io.StringIO()) as warnings:
            report(["noise", line(1, 50), line(2, 125254), line(2, 125254)], 2)
        self.assertIn("CSI total | 62652.000 | 125254.000 | 2", summary.getvalue())
        self.assertIn("CSI fcntl lock | 0.125 | 0.125", summary.getvalue())
        self.assertIn("cycle(s) [2]", warnings.getvalue())

    def test_incomplete_run_is_reported_and_rejected(self):
        with redirect_stdout(io.StringIO()) as summary, self.assertRaisesRegex(ValueError, "incomplete"):
            report([line(1, 55)], 2)
        self.assertIn("1/2 cycles recorded", summary.getvalue())


if __name__ == "__main__":
    unittest.main()
