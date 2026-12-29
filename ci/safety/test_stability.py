import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import stability as s


class StabilityTests(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        self.identity = dict(GITHUB_SHA="abc", GITHUB_RUN_ID="17", GITHUB_RUN_ATTEMPT="2",
                             TUNDRA_EXPORTER_IMAGE="image@sha256:123")
        self.times = dict(zip(s.METRICS, [6, 7, 9, 32, 34, 36, 55, 57]))

    def sample(self, i, stage="complete", **fields):
        path = self.root / f"fast-2-{i}" / s.TRIAL.name
        path.parent.mkdir(exist_ok=True)
        data = dict(self.identity, trial=i, stage=stage, ms=self.times, grace=s.EXPECTED_GRACE,
                    same_writer=True, retained_until_release=True, callback_verified=True)
        data.update(fields)
        path.write_text(json.dumps(data))
        return path

    def report(self, n):
        return s.report(self.root, list(range(1, n + 1)), self.identity)

    def test_full_lab_protocol_and_missing_phase(self):
        path = self.root / "fast-2-1" / s.TRIAL.name
        with patch.dict(os.environ, self.identity, TUNDRA_TRIAL="1"), patch.object(s, "TRIAL", path):
            s.record("setup")
            s.record("preflight")
            with self.assertRaises(RuntimeError):
                s.record("complete")
            s.record("partition")
            s.record("takeover", same_writer=True)
            s.record("lock checks", ms=self.times, grace=s.EXPECTED_GRACE)
            s.record("cleanup", retained_until_release=True, callback_verified=True)
            self.assertFalse(self.report(1)[1])
            s.record("complete")
        self.assertTrue(self.report(1)[1])

    def test_nearest_rank_preserves_the_longest_gap(self):
        for i in range(1, 21):
            self.sample(i, ms={**self.times, "I/O gap across transfer": 61 - i, "maximum I/O gap": 70})
        text, passed = self.report(20)
        self.assertTrue(passed)
        self.assertIn("| I/O gap across transfer | 50.0 | 59.0 | 60.0 |", text)
        self.assertIn("| maximum I/O gap | 70.0 | 70.0 | 70.0 |", text)
        self.assertIn("Verified lock recovery 20/20 (100.0%", text)

    def test_missing_failed_and_corrupt_trials_do_not_improve_percentiles(self):
        self.sample(1)
        self.sample(2, "lock checks", ms={**self.times, "I/O gap across transfer": 1})
        self.sample(3, "cleanup")
        self.sample(4).write_text("{")
        text, passed = self.report(5)
        self.assertFalse(passed)
        self.assertIn("1/5 complete", text)
        self.assertIn("Verified lock recovery 2/5 (40.0%", text)
        self.assertIn("| 4 | invalid |", text)
        self.assertIn("| 5 | missing |", text)
        self.assertIn("| I/O gap across transfer | 34.0 | 34.0 | 34.0 |", text)

    def test_reject_empty_or_duplicate_trial_plans(self):
        for trials in ([], [1, 1], [1, 3]):
            with self.assertRaises(ValueError):
                s.report(self.root, trials, self.identity)

    def test_reject_mixed_runs_replays_and_invalid_evidence(self):
        bad = [dict(GITHUB_SHA="other"), dict(TUNDRA_EXPORTER_IMAGE="other"),
               dict(GITHUB_RUN_ATTEMPT="1"), dict(GITHUB_RUN_ID="16"), dict(trial=1),
               dict(same_writer=False), dict(callback_verified=False), dict(retained_until_release=False),
               dict(ms={}), dict(ms={**self.times, "Ready": float("nan")}),
               dict(ms={**self.times, "first verified I/O": 2}), dict(ms={**self.times, "maximum I/O gap": 1})]
        bad.extend(dict(grace={**s.EXPECTED_GRACE, key: 1}) for key in s.EXPECTED_GRACE)
        for i, fields in enumerate(bad, 1):
            self.sample(i, **fields)
        text, passed = self.report(len(bad))
        self.assertFalse(passed)
        self.assertEqual(text.count("| invalid |"), len(bad))
        self.assertNotIn("P95", text)
