import unittest

import latency


class LatencyTests(unittest.TestCase):
    def setUp(self):
        events = ["power cut", "fenced", "A Ready=Unknown", "out-of-service taint applied", "old Pod gone",
                  "RequestResets", "reset batch returned", "manager restart requested", "manager rollout complete",
                  "new Lease holder observed", "new term confirmed", "RequestStandardStart", "AwaitStart",
                  "attaching", "attached", "gate requested", "Pod Ready", "VerifyService", "grace confirmed",
                  "Available", "Ready"]
        self.times = {name: i * 100 for i, name in enumerate(events)}
        self.times.update({"first verified I/O": 1550, "I/O gap across transfer": 1600})
        self.decisions = dict.fromkeys(("RequestResets", "RequestStandardStart", "AwaitStart",
                                       "VerifyService", "Available"), 50)

    def test_restart_and_early_io(self):
        result = latency.summary("E53", self.times, self.decisions)
        self.assertIn("| new Lease holder observed | 900.0 | 100.0 |", result)
        self.assertIn("50.0 ms after requesting gate removal", result)
        self.assertIn("| RequestStandardStart | 50.0 |", result)

    def test_steady_and_late_io(self):
        self.times["A Ready=False"] = self.times.pop("A Ready=Unknown")
        self.times["first verified I/O"] = 1850
        result = latency.summary("E54", self.times, self.decisions)
        self.assertNotIn("Lease holder", result)
        self.assertIn("350.0 ms after requesting gate removal", result)

    def test_missing_or_inconsistent_samples_fail(self):
        for key, value in (("first verified I/O", 1400), ("Ready", 0), ("attached", float("nan"))):
            with self.subTest(key=key), self.assertRaises(RuntimeError):
                latency.summary("E53", {**self.times, key: value}, self.decisions)
        del self.decisions["Available"]
        with self.assertRaises(KeyError):
            latency.summary("E53", self.times, self.decisions)

    def test_fast_detection_precedes_fence_proof_and_retirement(self):
        self.times.update({"disk locks released": 10, "heartbeat expired": 200, "fence proof verified": 310})
        self.assertNotIn("taint", latency.summary("E55", self.times, self.decisions))
        self.times["fence proof verified"] = 150
        with self.assertRaises(RuntimeError):
            latency.summary("E55", self.times, self.decisions)
