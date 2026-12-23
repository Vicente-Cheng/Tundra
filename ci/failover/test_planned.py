import unittest

import planned


class EvidenceTests(unittest.TestCase):
    def test_grace_requires_all_clients_and_both_reclaims(self):
        summary = f"INFO {planned.GRACE} {planned.EXPECTED}"
        self.assertFalse(planned.check_grace("starting"))
        self.assertTrue(planned.check_grace(summary))
        for bad in (summary.replace("2 of 2", "1 of 2"), summary.replace("2 reclaim", "1 reclaim"),
                    summary.replace("0 refused", "1 refused"), summary + "\n" + summary,
                    summary + "\nits lock is refused"):
            with self.assertRaises(RuntimeError):
                planned.check_grace(bad)

    def test_recovery_uses_the_first_completion_after_detach(self):
        report = {"verified_ns": [100, 300, 2300, 2500], "samples": 3, "fsync": 0.0018, "gap": 0.002}
        timing = planned.recovery(report, 200, 400, 600)
        self.assertEqual(timing["first verified I/O"], 0.0021)
        self.assertEqual(timing["I/O gap across transfer"], 0.002)

    def test_incomplete_or_impossible_trace_cannot_pass(self):
        for stamps in ([100, 300], [100, 500, 700], [100, 1000, 900], [250, 700]):
            with self.assertRaises(RuntimeError):
                planned.recovery({"verified_ns": stamps, "samples": len(stamps) - 1}, 200, 400, 600)


if __name__ == "__main__":
    unittest.main()
